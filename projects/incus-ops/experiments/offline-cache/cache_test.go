// This experiment uses synthetic secrets. It is not linked into incus-ops.
package offlinecache_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/protobuf"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state/impl/store"
	"github.com/cosi-project/runtime/pkg/state/impl/store/bolt"
	"github.com/cosi-project/runtime/pkg/state/impl/store/encryption"
	"github.com/google/uuid"
	"go.etcd.io/bbolt"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/sphr2k/incus-ops/internal/material"
)

const namespace = "offline-proof"
const resourceType = "OfflineCacheProofs.incus-ops.io"
const pendingFetchBucket = "offline-proof-fetch-in-progress"

// The experiment models these hypothetical provider classifications with
// synthetic errors. The material authority exposes only source availability.
var (
	errTransientOutage = errors.New("synthetic transient provider outage")
	errThrottled       = errors.New("synthetic provider throttling")
)

var (
	errUnavailable  = errors.New("offline resolution refused")
	errInvalidation = errors.New("offline cache invalidation failed")
	errFetchFence   = errors.New("offline cache fetch state is unavailable")
)

type authority struct {
	Scope, Binding, PolicyHash, KeySetHash string
	Epoch, Incarnation                     uuid.UUID
	Generation                             uint64
}

type record struct {
	Authority authority
	FetchedAt time.Time
	ExpiresAt time.Time
	Values    map[string]string
}

func (r record) DeepCopy() record {
	r.Values = maps.Clone(r.Values)
	return r
}

func (r *record) MarshalProto() ([]byte, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return protobuf.ProtoMarshal(wrapperspb.Bytes(data))
}

func (r *record) UnmarshalProto(data []byte) error {
	var payload wrapperspb.BytesValue
	if err := protobuf.ProtoUnmarshal(data, &payload); err != nil {
		return err
	}
	return json.Unmarshal(payload.Value, r)
}

type extension struct{}

func (extension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: resourceType, DefaultNamespace: namespace}
}

type cachedResource = typed.Resource[record, extension]

func init() {
	if err := protobuf.RegisterResource(resourceType, &cachedResource{}); err != nil {
		panic(err)
	}
}

type cacheStore struct {
	*bolt.BackingStore
	db *bbolt.DB

	mu               sync.Mutex
	generation       uint64
	pendingFetches   uint64
	durabilityFailed bool
}

func open(path string, key []byte, readOnly bool) (*cacheStore, error) {
	cipher := encryption.NewCipher(encryption.KeyProviderFunc(func() ([]byte, error) {
		if key == nil {
			return nil, errUnavailable
		}
		return key, nil
	}))
	db, err := bbolt.Open(path, 0600, &bbolt.Options{Timeout: time.Second, ReadOnly: readOnly})
	if err != nil {
		return nil, err
	}
	backing, err := bolt.NewBackingStore(func() (*bbolt.DB, error) {
		return db, nil
	}, encryption.NewMarshaler(store.ProtobufMarshaler{}, cipher))
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	cache := &cacheStore{BackingStore: backing, db: db}
	if err := cache.recoverInterruptedFetch(); err != nil {
		_ = cache.Close()
		return nil, errors.Join(errUnavailable, errFetchFence, err)
	}
	return cache, nil
}

func (db *cacheStore) recoverInterruptedFetch() error {
	var interrupted bool
	err := db.db.View(func(tx *bbolt.Tx) error {
		interrupted = tx.Bucket([]byte(pendingFetchBucket)) != nil
		return nil
	})
	if err != nil || !interrupted {
		return err
	}
	return db.db.Update(func(tx *bbolt.Tx) error {
		if err := retireScope(tx); err != nil {
			return err
		}
		return tx.DeleteBucket([]byte(pendingFetchBucket))
	})
}

// All encrypted records here share one provider config. Recovery can retire
// the COSI type bucket and clear the empty pending-fetch bucket atomically.
func retireScope(tx *bbolt.Tx) error {
	ns := tx.Bucket([]byte(namespace))
	if ns == nil || ns.Bucket([]byte(resourceType)) == nil {
		return nil
	}
	return ns.DeleteBucket([]byte(resourceType))
}

func put(ctx context.Context, db *cacheStore, id string, value record) error {
	md := resource.NewMetadata(namespace, resourceType, id, resource.VersionUndefined)
	return db.Put(ctx, namespace, resourceType, typed.NewResource[record, extension](md, value))
}

func load(ctx context.Context, db *cacheStore, id string) (record, error) {
	var value record
	found := false
	err := db.Load(ctx, func(ns resource.Namespace, typ resource.Type, res resource.Resource) error {
		if ns == namespace && typ == resourceType && res.Metadata().ID() == id {
			value = res.(*cachedResource).TypedSpec().DeepCopy()
			found = true
		}
		return nil
	})
	if err != nil || !found {
		return record{}, errUnavailable
	}
	return value, nil
}

type fetch struct {
	cache      *cacheStore
	generation uint64
	finished   bool
}

// Begin before calling the provider. A durable, empty bucket records that
// some response may not yet be reflected in the cache. Overlapping fetches
// share the marker, and only the last completion can clear it.
func (db *cacheStore) beginFetch() (*fetch, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.durabilityFailed {
		return nil, errors.Join(errUnavailable, errFetchFence)
	}
	if db.pendingFetches == 0 {
		err := db.db.Update(func(tx *bbolt.Tx) error {
			_, err := tx.CreateBucket([]byte(pendingFetchBucket))
			return err
		})
		if err != nil {
			db.durabilityFailed = true
			return nil, errors.Join(errUnavailable, errFetchFence, err)
		}
	}
	db.pendingFetches++
	return &fetch{cache: db, generation: db.generation}, nil
}

// finish runs with the cache lock held after the provider outcome is handled.
func (attempt *fetch) finish() error {
	db := attempt.cache
	attempt.finished = true
	db.pendingFetches--
	if db.pendingFetches != 0 || db.durabilityFailed {
		return nil
	}
	err := db.db.Update(func(tx *bbolt.Tx) error {
		return tx.DeleteBucket([]byte(pendingFetchBucket))
	})
	if err != nil {
		db.durabilityFailed = true
		return errors.Join(errUnavailable, errFetchFence, err)
	}
	return nil
}

func (attempt *fetch) store(ctx context.Context, id string, value record) (result error) {
	db := attempt.cache
	db.mu.Lock()
	defer db.mu.Unlock()
	if attempt.finished {
		return errUnavailable
	}
	defer func() { result = errors.Join(result, attempt.finish()) }()
	if attempt.generation != db.generation || db.durabilityFailed || ctx.Err() != nil {
		return errUnavailable
	}
	return put(ctx, db, id, value)
}

// fallback is called after an online fetch fails. An authorization denial or
// missing key retires all records in the config and fences outstanding fetches.
// Policy and time witnesses live outside the store.
func (attempt *fetch) fallback(ctx context.Context, id string, desired authority, now, clockFloor time.Time,
	ttl time.Duration, optedIn, policyCurrent bool, providerErr error,
) (values map[string]string, result error) {
	db := attempt.cache
	db.mu.Lock()
	defer db.mu.Unlock()
	if attempt.finished {
		return nil, errUnavailable
	}
	defer func() {
		if err := attempt.finish(); err != nil {
			values = nil
			result = errors.Join(result, err)
		}
	}()
	if errors.Is(providerErr, material.ErrSourceDenied) || errors.Is(providerErr, material.ErrSourceMissing) {
		db.generation++
		db.durabilityFailed = db.db.Update(retireScope) != nil
		if db.durabilityFailed {
			return nil, errors.Join(errUnavailable, errInvalidation)
		}
		return nil, errUnavailable
	}
	if attempt.generation != db.generation || db.durabilityFailed ||
		!optedIn || !policyCurrent || !errors.Is(providerErr, errTransientOutage) ||
		ttl <= 0 || clockFloor.IsZero() || now.Before(clockFloor) || ctx.Err() != nil {
		return nil, errUnavailable
	}
	value, err := load(ctx, db, id)
	if err != nil || ctx.Err() != nil || value.Authority != desired || now.Before(value.FetchedAt) || !now.Before(value.ExpiresAt) ||
		now.Sub(value.FetchedAt) >= ttl || len(value.Values) == 0 {
		return nil, errUnavailable
	}
	return value.Values, nil
}

func randomKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return key
}

func resourceFixture() (string, record) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return uuid.NewString(), record{
		Authority: authority{
			Scope: "synthetic-provider-private-scope", Binding: "synthetic-binding-identity", KeySetHash: "synthetic-key-set-hash",
			Epoch: uuid.New(), Incarnation: uuid.New(), Generation: 9, PolicyHash: "synthetic-policy-hash",
		},
		FetchedAt: now, ExpiresAt: now.Add(time.Minute), Values: map[string]string{"SYNTHETIC_KEY_NAME": "SYNTHETIC_PROVIDER_VALUE"},
	}
}

func openFixture(t *testing.T, path string, key []byte) *cacheStore {
	t.Helper()
	db, err := open(path, key, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func beginFixtureFetch(t *testing.T, db *cacheStore) *fetch {
	t.Helper()
	attempt, err := db.beginFetch()
	if err != nil {
		t.Fatal(err)
	}
	return attempt
}

func TestEncryptedCacheMetadataRestoreAndKeyRotation(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.db")
	key := randomKey(t)
	id, value := resourceFixture()
	db := openFixture(t, path, key)
	if err := put(ctx, db, id, value); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, plaintext := range []string{value.Authority.Binding, value.Authority.Scope, value.Authority.KeySetHash, value.Authority.PolicyHash,
		"SYNTHETIC_KEY_NAME", "SYNTHETIC_PROVIDER_VALUE"} {
		if bytes.Contains(backup, []byte(plaintext)) {
			t.Fatal("private record data was found in the raw database")
		}
	}
	for _, plaintext := range []string{namespace, resourceType, id} {
		if !bytes.Contains(backup, []byte(plaintext)) {
			t.Fatal("expected to observe the Bolt bucket or its opaque key")
		}
	}
	if bytes.Contains(backup, key) {
		t.Fatal("key material was found in the database")
	}

	reopened := openFixture(t, path, key)
	restored, err := load(ctx, reopened, id)
	if err != nil || restored.Authority != value.Authority || !maps.Equal(restored.Values, value.Values) {
		t.Fatal("restart failed to decrypt the original record")
	}
	backupPath := filepath.Join(dir, "restored.db")
	if err := os.WriteFile(backupPath, backup, 0600); err != nil {
		t.Fatal(err)
	}
	for _, wrong := range [][]byte{nil, randomKey(t)} {
		unreadable := openFixture(t, backupPath, wrong)
		if _, err := load(ctx, unreadable, id); !errors.Is(err, errUnavailable) {
			t.Fatal("record opened without the matching key")
		}
		if err := unreadable.Close(); err != nil {
			t.Fatal(err)
		}
	}
	oldCopy := openFixture(t, backupPath, key)
	if got, err := load(ctx, oldCopy, id); err != nil || !maps.Equal(got.Values, value.Values) {
		t.Fatal("backup did not restore with the matching key")
	}

	newPath := filepath.Join(dir, "rotated.db")
	newKey := randomKey(t)
	rotated := openFixture(t, newPath, newKey)
	// Rotation creates a fresh encrypted database instead of mutating the key
	// of a COSI Cipher. The caller must commit its key/database pair together.
	if err := put(ctx, rotated, id, restored); err != nil {
		t.Fatal(err)
	}
	if err := rotated.Close(); err != nil {
		t.Fatal(err)
	}
	oldCipher := openFixture(t, newPath, key)
	if _, err := load(ctx, oldCipher, id); !errors.Is(err, errUnavailable) {
		t.Fatal("old key opened the newly encrypted database")
	}
	if err := oldCipher.Close(); err != nil {
		t.Fatal(err)
	}
	newCipher := openFixture(t, newPath, newKey)
	if got, err := load(ctx, newCipher, id); err != nil || !maps.Equal(got.Values, value.Values) {
		t.Fatal("rotation lost the synthetic record")
	}
}

func TestOfflineGateRejectsExpiredRevokedAndRolledBackRecords(t *testing.T) {
	ctx := t.Context()
	db := openFixture(t, filepath.Join(t.TempDir(), "cache.db"), randomKey(t))
	id, value := resourceFixture()
	if err := put(ctx, db, id, value); err != nil {
		t.Fatal(err)
	}
	now := value.FetchedAt.Add(15 * time.Second)
	ttl := time.Minute
	clockFloor := value.FetchedAt.Add(5 * time.Second)
	if got, err := beginFixtureFetch(t, db).fallback(ctx, id, value.Authority, now, clockFloor, ttl, true, true, errTransientOutage); err != nil || !maps.Equal(got, value.Values) {
		t.Fatal("well-scoped transient outage failed to resolve")
	}
	changedPolicy := value.Authority
	changedPolicy.Generation++
	changedPolicy.PolicyHash = strings.Repeat("a", 64)
	changedEpoch := value.Authority
	changedEpoch.Epoch = uuid.New()
	changedIncarnation := value.Authority
	changedIncarnation.Incarnation = uuid.New()
	for _, test := range []struct {
		name      string
		authority authority
		now       time.Time
		ttl       time.Duration
		optedIn   bool
		current   bool
		provider  error
	}{
		{"expired", value.Authority, value.ExpiresAt, ttl, true, true, errTransientOutage},
		{"shortened TTL", value.Authority, now, time.Second, true, true, errTransientOutage},
		{"clock rollback", value.Authority, clockFloor.Add(-time.Second), ttl, true, true, errTransientOutage},
		{"restored database with old policy", changedPolicy, now, ttl, true, true, errTransientOutage},
		{"old policy epoch", changedEpoch, now, ttl, true, true, errTransientOutage},
		{"stale instance incarnation", changedIncarnation, now, ttl, true, true, errTransientOutage},
		{"revocation", value.Authority, now, ttl, true, false, errTransientOutage},
		{"online default", value.Authority, now, ttl, false, true, errTransientOutage},
		{"provider throttled", value.Authority, now, ttl, true, true, errThrottled},
		{"unclassified provider error", value.Authority, now, ttl, true, true, material.ErrSourceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			values, err := beginFixtureFetch(t, db).fallback(ctx, id, test.authority, test.now, clockFloor, test.ttl, test.optedIn, test.current, test.provider)
			if !errors.Is(err, errUnavailable) || values != nil {
				t.Fatal("offline policy exposed a cached response")
			}
		})
	}
	if values, err := beginFixtureFetch(t, db).fallback(ctx, id, value.Authority, now, time.Time{}, ttl, true, true, errTransientOutage); !errors.Is(err, errUnavailable) || values != nil {
		t.Fatal("a missing clock witness exposed a cached response")
	}
}

func TestObservedProviderDenialRetiresCacheBeforeLaterOutage(t *testing.T) {
	for _, denial := range []error{material.ErrSourceDenied, material.ErrSourceMissing} {
		t.Run(denial.Error(), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "cache.db")
			key := randomKey(t)
			id, value := resourceFixture()
			otherID, other := resourceFixture()
			other.Authority = value.Authority
			other.Authority.Binding = "second-synthetic-binding"
			now := value.FetchedAt.Add(15 * time.Second)
			db := openFixture(t, path, key)
			if err := put(ctx, db, id, value); err != nil {
				t.Fatal(err)
			}
			if err := put(ctx, db, otherID, other); err != nil {
				t.Fatal(err)
			}
			if values, err := beginFixtureFetch(t, db).fallback(ctx, id, value.Authority, now, value.FetchedAt, time.Minute, true, true, denial); !errors.Is(err, errUnavailable) || errors.Is(err, errInvalidation) || values != nil {
				t.Fatal("offline cache responded to an explicit denial")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened := openFixture(t, path, key)
			if values, err := beginFixtureFetch(t, reopened).fallback(ctx, id, value.Authority, now.Add(time.Second), value.FetchedAt, time.Minute, true, true, errTransientOutage); !errors.Is(err, errUnavailable) || values != nil {
				t.Fatal("a later outage revived a previously denied cache record")
			}
			if values, err := beginFixtureFetch(t, reopened).fallback(ctx, otherID, other.Authority, now.Add(time.Second), other.FetchedAt, time.Minute, true, true, errTransientOutage); !errors.Is(err, errUnavailable) || values != nil {
				t.Fatal("a provider denial or missing key left a binding with shared keys usable")
			}
		})
	}
}

func TestCacheInvalidationFailureIsReportedWithoutValues(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "cache.db"), randomKey(t))
	id, value := resourceFixture()
	attempt := beginFixtureFetch(t, db)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	values, err := attempt.fallback(t.Context(), id, value.Authority, value.FetchedAt, value.FetchedAt, time.Minute, true, true, material.ErrSourceDenied)
	if !errors.Is(err, errUnavailable) || !errors.Is(err, errInvalidation) || values != nil {
		t.Fatal("an invalidation failure was not reported as a cache refusal")
	}
}

func TestRestoredCacheCannotOverrideIndependentPolicy(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.db")
	key := randomKey(t)
	id, value := resourceFixture()
	db := openFixture(t, path, key)
	if err := put(ctx, db, id, value); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	active := openFixture(t, path, key)
	ptr := resource.NewMetadata(namespace, resourceType, id, resource.VersionUndefined)
	if err := active.Destroy(ctx, namespace, resourceType, ptr); err != nil {
		t.Fatal(err)
	}
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, backup, 0600); err != nil {
		t.Fatal(err)
	}
	restored := openFixture(t, path, key)
	if _, err := load(ctx, restored, id); err != nil {
		t.Fatal("fixture did not restore the retired, decryptable cache record")
	}
	now := value.FetchedAt.Add(15 * time.Second)
	replacement := value.Authority
	replacement.Generation++
	if values, err := beginFixtureFetch(t, restored).fallback(ctx, id, replacement, now, value.FetchedAt, time.Minute, true, true, errTransientOutage); !errors.Is(err, errUnavailable) || values != nil {
		t.Fatal("restoring the encrypted database revived retired authority")
	}
	// The same ciphertext is still acceptable if the policy witness is also
	// rolled back within the TTL. Encryption alone provides no rollback proof.
	if values, err := beginFixtureFetch(t, restored).fallback(ctx, id, value.Authority, now, value.FetchedAt, time.Minute, true, true, errTransientOutage); err != nil || !maps.Equal(values, value.Values) {
		t.Fatal("fixture did not demonstrate the joint-rollback limitation")
	}
}

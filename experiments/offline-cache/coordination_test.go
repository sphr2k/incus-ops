package offlinecache_test

import (
	"errors"
	"maps"
	"path/filepath"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/broker"
)

func TestProviderDenialFencesInFlightFetches(t *testing.T) {
	for _, denial := range []error{broker.ErrProviderDenied, broker.ErrSecretMissing} {
		t.Run(denial.Error(), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "cache.db")
			key := randomKey(t)
			db := openFixture(t, path, key)
			id, value := resourceFixture()
			now := value.FetchedAt.Add(15 * time.Second)
			if err := db.beginFetch().store(ctx, id, value); err != nil {
				t.Fatal(err)
			}
			oldSuccess := db.beginFetch()
			oldOutage := db.beginFetch()

			deniedID, denied := resourceFixture()
			denied.Authority.Scope = value.Authority.Scope
			denied.Authority.Binding = "second-synthetic-binding"
			got, err := db.beginFetch().fallback(ctx, deniedID, denied.Authority, now,
				value.FetchedAt, time.Minute, true, true, denial)
			if got != nil || !errors.Is(err, errUnavailable) || errors.Is(err, errInvalidation) {
				t.Fatalf("definitive provider error did not retire the cache: %v", err)
			}
			if err := oldSuccess.store(ctx, id, value); !errors.Is(err, errUnavailable) {
				t.Fatalf("an older online success repopulated the cache: %v", err)
			}
			// A new online success can establish cache state again.
			if err := db.beginFetch().store(ctx, deniedID, denied); err != nil {
				t.Fatalf("fresh online success could not populate the cache: %v", err)
			}
			got, err = oldOutage.fallback(ctx, deniedID, denied.Authority, now,
				denied.FetchedAt, time.Minute, true, true, broker.ErrProviderTransient)
			if got != nil || !errors.Is(err, errUnavailable) {
				t.Fatal("obsolete fetch used a cache record after the denial")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openFixture(t, path, key)
			got, err = db.beginFetch().fallback(ctx, id, value.Authority, now,
				value.FetchedAt, time.Minute, true, true, broker.ErrProviderTransient)
			if got != nil || !errors.Is(err, errUnavailable) {
				t.Fatal("restart revived records from before the denial")
			}

			got, err = db.beginFetch().fallback(ctx, deniedID, denied.Authority, now,
				denied.FetchedAt, time.Minute, true, true, broker.ErrProviderTransient)
			if err != nil || !maps.Equal(got, denied.Values) {
				t.Fatal("fresh cache record was unavailable in a subsequent outage")
			}
		})
	}
}

func TestFailedInvalidationDisablesReadableCache(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "cache.db")
	key := randomKey(t)
	db := openFixture(t, path, key)
	id, value := resourceFixture()
	if err := db.beginFetch().store(ctx, id, value); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	readOnly, err := open(path, key, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = readOnly.Close() })
	now := value.FetchedAt.Add(15 * time.Second)
	got, err := readOnly.beginFetch().fallback(ctx, id, value.Authority, now,
		value.FetchedAt, time.Minute, true, true, broker.ErrProviderDenied)
	if got != nil || !errors.Is(err, errInvalidation) {
		t.Fatal("read-only database did not report the failed invalidation")
	}
	if _, err := load(ctx, readOnly, id); err != nil {
		t.Fatal("fixture no longer contains the old, readable record")
	}
	got, err = readOnly.beginFetch().fallback(ctx, id, value.Authority, now,
		value.FetchedAt, time.Minute, true, true, broker.ErrProviderTransient)
	if got != nil || !errors.Is(err, errUnavailable) {
		t.Fatal("a later outage used a readable record after invalidation failed")
	}
}

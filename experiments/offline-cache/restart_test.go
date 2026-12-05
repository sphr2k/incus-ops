package offlinecache_test

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"github.com/sphr2k/incus-ops/internal/broker"
)

const crashFixtureEnv = "INCUS_OPS_OFFLINE_CACHE_CRASH_FIXTURE"
const interruptedAfterFetch = 41

func TestInterruptedFetchRetiresCacheOnRestart(t *testing.T) {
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
	if err := os.WriteFile(filepath.Join(dir, "key"), key, 0600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInterruptedFetchProcess$")
	cmd.Env = append(os.Environ(), crashFixtureEnv+"="+dir)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != interruptedAfterFetch {
		t.Fatalf("fixture did not stop after the provider denial: %v\n%s", err, output)
	}

	// Confirm that the abrupt stop left the previous ciphertext and an
	// outstanding fetch together. Neither may count as settled authority.
	raw, err := bbolt.Open(path, 0600, &bbolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	err = raw.View(func(tx *bbolt.Tx) error {
		if tx.Bucket([]byte(pendingFetchBucket)) == nil {
			return errors.New("the first completion cleared the marker for the remaining request")
		}
		ns := tx.Bucket([]byte(namespace))
		if ns == nil || ns.Bucket([]byte(resourceType)) == nil || ns.Bucket([]byte(resourceType)).Get([]byte(id)) == nil {
			return errors.New("the process did not stop before invalidation")
		}
		return nil
	})
	if err := errors.Join(err, raw.Close()); err != nil {
		t.Fatal(err)
	}

	readOnly, err := open(path, key, true)
	if readOnly != nil {
		_ = readOnly.Close()
	}
	if readOnly != nil || !errors.Is(err, errFetchFence) {
		t.Fatal("read-only reopen accepted a cache with an interrupted fetch")
	}

	reopened := openFixture(t, path, key)
	now := value.FetchedAt.Add(15 * time.Second)
	got, err := beginFixtureFetch(t, reopened).fallback(ctx, id, value.Authority, now,
		value.FetchedAt, time.Minute, true, true, broker.ErrProviderTransient)
	if got != nil || !errors.Is(err, errUnavailable) {
		t.Fatal("restart revived records after a provider denial interrupted before invalidation")
	}
	if _, err := load(ctx, reopened, id); !errors.Is(err, errUnavailable) {
		t.Fatal("restart left records with an uncertain provider decision in the cache")
	}

	freshID, fresh := resourceFixture()
	if err := beginFixtureFetch(t, reopened).store(ctx, freshID, fresh); err != nil {
		t.Fatalf("could not cache a fresh online success after recovery: %v", err)
	}
	got, err = beginFixtureFetch(t, reopened).fallback(ctx, freshID, fresh.Authority, now,
		fresh.FetchedAt, time.Minute, true, true, broker.ErrProviderTransient)
	if err != nil || !maps.Equal(got, fresh.Values) {
		t.Fatal("the fresh online success did not restore fallback")
	}
}

// The subprocess terminates after observing a denial and before the request
// can report it to the cache. In-process cleanup must run only on normal exit.
func TestInterruptedFetchProcess(t *testing.T) {
	dir := os.Getenv(crashFixtureEnv)
	if dir == "" {
		t.Skip("subprocess fixture")
	}
	key, err := os.ReadFile(filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	db := openFixture(t, filepath.Join(dir, "cache.db"), key)
	first := beginFixtureFetch(t, db)
	beginFixtureFetch(t, db)
	if values, err := first.fallback(t.Context(), "", authority{}, time.Time{}, time.Time{},
		0, false, false, broker.ErrProviderUnavailable); values != nil || !errors.Is(err, errUnavailable) {
		t.Fatal("expected the first request to finish without modifying the cache")
	}
	denied := func() error { return broker.ErrProviderDenied }
	if errors.Is(denied(), broker.ErrProviderDenied) {
		os.Exit(interruptedAfterFetch)
	}
	t.Fatal("synthetic provider unexpectedly succeeded")
}

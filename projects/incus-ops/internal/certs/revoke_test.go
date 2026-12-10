package certs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/caddyserver/certmagic"
)

// failingDeleteStorage fails deletion of the listed keys.
type failingDeleteStorage struct {
	certmagic.Storage
	failKeys []string
}

func (s *failingDeleteStorage) Delete(ctx context.Context, key string) error {
	if slices.Contains(s.failKeys, key) {
		return errors.New("storage unavailable")
	}
	return s.Storage.Delete(ctx, key)
}

func TestRevokeReportsPrivateStorageFailureAndCompletesOnRetry(t *testing.T) {
	ctx := t.Context()
	storageDir, exportDir := filepath.Join(t.TempDir(), "storage"), filepath.Join(t.TempDir(), "export")
	mgr, err := NewManager(Config{StorageDir: storageDir, ExportDir: exportDir, ACMEEmail: "ops@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	storage := &failingDeleteStorage{Storage: mgr.storage, failKeys: []string{storagePrivKey("edge"), storagePrefix + "/edge"}}
	mgr.storage = storage

	chainPEM, keyPEM := selfSignedPair(t, []string{"edge.example.test"})
	for key, value := range map[string][]byte{storageCertKey("edge"): chainPEM, storagePrivKey("edge"): keyPEM, storageGenKey("edge"): []byte("gen")} {
		if err := storage.Store(ctx, key, value); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := mgr.exporter.Export("edge", chainPEM, keyPEM); err != nil {
		t.Fatal(err)
	}

	if held, err := mgr.Held(ctx); err != nil || len(held) != 1 || held[0] != "edge" {
		t.Fatalf("held material = %v, %v; want [edge]", held, err)
	}

	if err := mgr.Revoke("edge"); err == nil {
		t.Fatal("revocation hid a private storage deletion failure")
	}
	if _, err := os.Stat(filepath.Join(exportDir, "edge")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("exported material is still served after a failed revocation: %v", err)
	}
	if storage.Exists(ctx, storageCertKey("edge")) || storage.Exists(ctx, storageGenKey("edge")) {
		t.Fatal("one failed deletion stopped the remaining cleanup")
	}
	if held, err := mgr.Held(ctx); err != nil || len(held) != 1 || held[0] != "edge" {
		t.Fatalf("material left by a failed revocation is not reported as held: %v, %v", held, err)
	}

	storage.failKeys = nil
	if err := mgr.Revoke("edge"); err != nil {
		t.Fatalf("retry after storage recovery: %v", err)
	}
	if storage.Exists(ctx, storagePrivKey("edge")) {
		t.Fatal("retry left private key material behind")
	}
	if held, err := mgr.Held(ctx); err != nil || len(held) != 0 {
		t.Fatalf("held material after revocation = %v, %v", held, err)
	}
	if err := mgr.Revoke("edge"); err != nil {
		t.Fatalf("revoking already absent material: %v", err)
	}
}

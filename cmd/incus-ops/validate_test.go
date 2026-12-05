package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "volume.json")
	if err := os.WriteFile(path, []byte(`{"apiVersion":"incus-ops.io/v1alpha1","kind":"StorageVolume","metadata":{"name":"data"},"spec":{"pool":"local"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	checkRun(t, []string{"reconcile", "validate", "-project", "test", path}, 0, "Validated 1 manifest(s)")
	checkRun(t, []string{"reconcile", "validate", path}, 1, "requires valid name and project")
	checkRun(t, []string{"reconcile", "validate", "-project", "test", "-management-identity", path}, 1, "requires one Project and one IncusOps")
	checkRun(t, []string{"reconcile", "validate", "-project", "test", path, path}, 1, "duplicate StorageVolume identity")
}

func TestValidateCommandAcceptsBlockYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "volume.yaml")
	if err := os.WriteFile(path, []byte(`apiVersion: "incus-ops.io/v1alpha1"
kind: "StorageVolume"
metadata: {name: "data"}
spec:
  pool: local
`), 0600); err != nil {
		t.Fatal(err)
	}
	checkRun(t, []string{"reconcile", "validate", "-project", "test", path}, 0, "Validated 1 manifest(s)")
}

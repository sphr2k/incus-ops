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

func TestRenderDeploymentDirectory(t *testing.T) {
	root := filepath.Join("..", "..", "examples", "platform-config")
	checkRun(t, []string{"reconcile", "validate", "-project", "test", root}, 0, "Validated 3 manifest(s)")
	checkRun(t, []string{"reconcile", "render", "-project", "test", root}, 0, "https://*.homelab.example.test")

	dir := t.TempDir()
	path := filepath.Join(dir, "bad.yaml.gotmpl")
	if err := os.WriteFile(path, []byte("kind: {{ .Platform.missing }}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	checkRun(t, []string{"reconcile", "render", dir}, 1, "evaluation failed")
	if err := os.WriteFile(path, []byte("kind: Unexpected\n"), 0600); err != nil {
		t.Fatal(err)
	}
	checkRun(t, []string{"reconcile", "render", dir}, 1, "unsupported apiVersion")
	if err := os.Symlink(path, filepath.Join(dir, "link.gotmpl")); err != nil {
		t.Fatal(err)
	}
	checkRun(t, []string{"reconcile", "validate", dir}, 1, "not a regular file")
}

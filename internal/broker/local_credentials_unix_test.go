//go:build linux || darwin

package broker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestLocalCredentialRejectsUnsafeEntries(t *testing.T) {
	root := t.TempDir()
	source := policy.LocalSource{
		Volume: "ops-fixture", Directory: "private",
		UID: uint32(os.Geteuid()), GID: uint32(os.Getegid()),
	}
	dir := filepath.Join(root, source.Volume, source.Directory)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(dir, "value")
	if err := os.WriteFile(private, []byte("fixture"), 0o400); err != nil {
		t.Fatal(err)
	}
	if data, err := readLocalCredential(root, source, "value", 12); err != nil || string(data) != "fixture" {
		t.Fatalf("private credential unreadable: %v", err)
	}
	if err := os.Symlink("value", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"link", "missing", "../value"} {
		if _, err := readLocalCredential(root, source, file, 12); err == nil {
			t.Fatalf("accepted unsafe or missing entry %q", file)
		}
	}
	if err := os.Chmod(private, 0o444); err != nil {
		t.Fatal(err)
	}
	if _, err := readLocalCredential(root, source, "value", 12); err == nil {
		t.Fatal("accepted a group-readable credential")
	}
	if err := os.Chmod(private, 0o400); err != nil {
		t.Fatal(err)
	}
	wrongOwner := source
	wrongOwner.UID++
	if _, err := readLocalCredential(root, wrongOwner, "value", 12); err == nil {
		t.Fatal("accepted a credential owned by the wrong identity")
	}
}

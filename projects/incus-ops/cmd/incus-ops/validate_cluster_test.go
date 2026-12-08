package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateClusterPlacement(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "volume.yaml")
	if err := os.WriteFile(file, []byte(`{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: data}, spec: {pool: local, placement: {member: node-a}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{file, dir} {
		for _, member := range []string{"", "node-a", "node-b"} {
			args := []string{"-project", "lab"}
			if member != "" {
				args = append(args, "-cluster-member", member)
			}
			var out, diagnostic strings.Builder
			if code := localManifests(append(args, input), &out, &diagnostic, false); (code == 0) != (member == "node-a") {
				t.Fatalf("member %q: exit %d: %s", member, code, diagnostic.String())
			}
		}
	}
}

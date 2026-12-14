package journal

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// pruneSnapshot decodes the monitoring management fixture shared by journal tests.
func pruneSnapshot(t *testing.T, include, enabled bool) manifest.Set {
	t.Helper()
	root := "../../examples/monitoring/gitops"
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var inputs []io.Reader
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		raw := string(data)
		if entry.Name() == "management.yaml" {
			raw = strings.Replace(raw, manifest.Version, manifest.LifecycleVersion, 1)
			if !enabled {
				raw = strings.Replace(raw, "spec:\n", "spec:\n  prune: false\n", 1)
			}
		}
		inputs = append(inputs, strings.NewReader(raw))
	}
	if include {
		inputs = append(inputs, strings.NewReader(`{
apiVersion: "incus-ops.io/v1alpha3", kind: "Instance", metadata: {name: "prune-fixture"},
spec: {incus: {type: "container", source: {type: "image", protocol: "oci", server: "https://registry.example", alias: "example/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}
}`))
	}
	set, err := manifest.Decode("", inputs...)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

package manifest

import (
	"strings"
	"testing"
)

// What a gitPath may name depends on where the reference stands. A directory
// is a tree of files: it cannot be one environment value, one value inside a
// structured document, or Base64-encoded as a whole.
func TestGitPathDirectoryIsAcceptedOnlyAsAFileTree(t *testing.T) {
	directory := map[string]AssetEntry{"assets/dir": {IsDir: true, Files: map[string][]byte{"a.yaml": []byte("a: 1\n")}}}
	file := map[string]AssetEntry{"assets/dir": {Data: []byte("plain\n")}}
	configuration := func(spec string) Set {
		t.Helper()
		set, err := Decode("prod", strings.NewReader(`apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: fixture, project: prod }
spec:
`+spec))
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		return set
	}
	for _, test := range []struct {
		name, spec string
		assets     map[string]AssetEntry
		rejected   string
	}{
		{"directory as a file tree", "  files:\n    /etc/app/tree:\n      valueFrom: { gitPath: assets/dir }\n", directory, ""},
		{"directory as a tree child", "  files:\n    /etc/app/tree:\n      tree:\n        sub:\n          valueFrom: { gitPath: assets/dir }\n", directory, ""},
		{"file as an environment value", "  env:\n    VALUE:\n      valueFrom: { gitPath: assets/dir }\n", file, ""},
		{"file inside a structured document", "  files:\n    /etc/app/doc.yaml:\n      yaml:\n        key:\n          valueFrom: { gitPath: assets/dir }\n", file, ""},
		{"directory as an environment value", "  env:\n    VALUE:\n      valueFrom: { gitPath: assets/dir }\n", directory, "cannot reference gitPath directory"},
		{"directory inside a structured document", "  files:\n    /etc/app/doc.yaml:\n      yaml:\n        key:\n          valueFrom: { gitPath: assets/dir }\n", directory, "cannot embed gitPath directory"},
		{"directory inside a structured tree child", "  files:\n    /etc/app/tree:\n      tree:\n        doc.json:\n          json:\n            key:\n              valueFrom: { gitPath: assets/dir }\n", directory, "cannot embed gitPath directory"},
		{"directory with Base64 encoding", "  files:\n    /etc/app/tree:\n      valueFrom: { gitPath: assets/dir, encoding: Base64 }\n", directory, "cannot use Base64"},
	} {
		t.Run(test.name, func(t *testing.T) {
			set := configuration(test.spec)
			if refs := set.ReferencedGitPaths(); len(refs) != 1 || refs[0] != "assets/dir" {
				t.Fatalf("referenced gitPaths = %v", refs)
			}
			err := set.BindAssets("", test.assets)
			switch {
			case test.rejected == "" && err != nil:
				t.Fatalf("rejected: %v", err)
			case test.rejected != "" && (err == nil || !strings.Contains(err.Error(), test.rejected)):
				t.Fatalf("error = %v, want %q", err, test.rejected)
			}
		})
	}
}

package manifest

import (
	"strings"
	"testing"
)

func TestProjectSnapshotRestriction(t *testing.T) {
	const project = `apiVersion: incus-ops.io/v1alpha1
kind: Project
metadata: {name: sandbox}
spec:
  incus:
    config:
      restricted.snapshots: "VALUE"
`
	for _, value := range []string{"allow", "block", "unexpected"} {
		t.Run(value, func(t *testing.T) {
			set, err := Decode("", strings.NewReader(strings.Replace(project, "VALUE", value, 1)))
			if value == "unexpected" {
				if err == nil {
					t.Fatal("invalid snapshot restriction accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cfg := set.Project.Spec.Incus.Config
			if cfg["restricted"] != "true" || cfg["restricted.snapshots"] != value {
				t.Fatalf("unexpected project restrictions: %v", cfg)
			}
		})
	}
}

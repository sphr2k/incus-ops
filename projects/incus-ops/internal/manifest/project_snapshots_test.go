package manifest

import (
	"strings"
	"testing"
)

func TestProjectSnapshotAndBackupRestrictions(t *testing.T) {
	const project = `apiVersion: incus-ops.io/v1alpha1
kind: Project
metadata: {name: sandbox}
spec:
  incus:
    config:
      KEY: "VALUE"
`
	for _, key := range []string{"restricted.snapshots", "restricted.backups"} {
		for _, value := range []string{"allow", "block", "unexpected"} {
			t.Run(key+"/"+value, func(t *testing.T) {
				set, err := Decode("", strings.NewReader(strings.NewReplacer("KEY", key, "VALUE", value).Replace(project)))
				if value == "unexpected" {
					if err == nil {
						t.Fatal("invalid project restriction accepted")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				cfg := set.Project.Spec.Incus.Config
				if cfg["restricted"] != "true" || cfg[key] != value {
					t.Fatalf("unexpected project restrictions: %v", cfg)
				}
			})
		}
	}
}

package manifest

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func lifecycleManifest(version, name, instanceType, extra string) []byte {
	return fmt.Appendf(nil, "apiVersion: %s\nkind: Instance\nmetadata: {name: %s, project: example}\nspec:\n  incus:\n    type: %s\n%s", version, name, instanceType, extra)
}

func TestLifecycleMigration(t *testing.T) {
	oci := "    source: {type: image, protocol: oci, server: 'https://registry.example', alias: 'demo/app@sha256:" + strings.Repeat("a", 64) + "'}\n"
	legacy := Lifecycle{"Unmanaged", "Persistent", "Manual", "Retain"}
	disposable := Lifecycle{"Running", "Disposable", "RecreateRoot", "Delete"}
	for _, tc := range []struct {
		name, version, kind, extra string
		want                       Lifecycle
		invalid                    bool
	}{
		{"v1alpha1", Version, "container", oci, legacy, false},
		{"v1alpha2", InstanceVersion, "container", oci, Lifecycle{"Running", "Persistent", "Manual", "Retain"}, false},
		{"OCI", lifecyclePreviewVersion, "container", oci, disposable, false},
		{"system", lifecyclePreviewVersion, "container", "", legacy, false},
		{"VM", lifecyclePreviewVersion, "virtual-machine", "", legacy, false},
		{"persistent", lifecyclePreviewVersion, "container", oci + "  rootLifecycle: Persistent\n", Lifecycle{"Running", "Persistent", "Manual", "Retain"}, false},
		{"explicit", lifecyclePreviewVersion, "container", oci + "  powerState: Stopped\n  deletionPolicy: Retain\n  updatePolicy: Manual\n", Lifecycle{"Stopped", "Disposable", "Manual", "Retain"}, false},
		{"restart disabled", lifecyclePreviewVersion, "container", oci + "  allowRestart: false\n", Lifecycle{"Running", "Disposable", "Manual", "Delete"}, false},
		{"persistent delete", lifecyclePreviewVersion, "container", oci + "  rootLifecycle: Persistent\n  deletionPolicy: Delete\n", Lifecycle{}, true},
		{"persistent rebuild", lifecyclePreviewVersion, "container", oci + "  rootLifecycle: Persistent\n  updatePolicy: RecreateRoot\n", Lifecycle{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := lifecycleManifest(Version, "app", "container", oci)
			proposed := lifecycleManifest(tc.version, "app", tc.kind, tc.extra)
			plan, err := PlanLifecycleMigration("", [][]byte{before}, [][]byte{proposed})
			if tc.invalid {
				if err == nil {
					t.Fatal("unsafe lifecycle accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Instances) != 1 || !plan.PreviewOnly || plan.PreviousPrune || plan.ProposedPrune ||
				*plan.Instances[0].Previous != legacy || *plan.Instances[0].Proposed != tc.want {
				t.Fatalf("unexpected migration plan %+v", plan)
			}
			if tc.version == lifecyclePreviewVersion {
				if _, err := DecodeFiles("", [][]byte{proposed}); err == nil {
					t.Fatal("live decoder accepted preview version")
				}
				set, err := DecodeFiles("", [][]byte{before})
				if err != nil {
					t.Fatal(err)
				}
				snapshot, err := EncodeSnapshot(set)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := DecodeSnapshot(bytes.ReplaceAll(snapshot, []byte(Version), []byte(lifecyclePreviewVersion))); err == nil {
					t.Fatal("journal decoder accepted preview version")
				}
			}
		})
	}
}

func TestLifecycleMigrationPreservesRemovedLegacyIntent(t *testing.T) {
	before := lifecycleManifest(Version, "removed", "container", "")
	after := lifecycleManifest(lifecyclePreviewVersion, "added", "container", "")
	plan, err := PlanLifecycleMigration("", [][]byte{before}, [][]byte{after})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Instances) != 2 || plan.Instances[0].Previous != nil ||
		plan.Instances[1].Proposed != nil || plan.Instances[1].Previous.DeletionPolicy != "Retain" {
		t.Fatalf("unexpected migration plan %+v", plan)
	}
}

func TestLifecycleMigrationResolvesImageReference(t *testing.T) {
	before := lifecycleManifest(Version, "app", "container", "")
	proposed := lifecycleManifest(lifecyclePreviewVersion, "app", "container", "  imageRef: {name: pinned}\n")
	image := fmt.Appendf(nil, `apiVersion: %s
kind: Image
metadata: {name: pinned, project: example}
spec:
  architecture: x86_64
  source:
    oci: {registry: 'https://registry.example', repository: 'demo/app', digest: 'sha256:%s'}
`, Version, strings.Repeat("a", 64))
	plan, err := PlanLifecycleMigration("", [][]byte{before}, [][]byte{proposed, image})
	if err != nil {
		t.Fatal(err)
	}
	if got := *plan.Instances[0].Proposed; got != (Lifecycle{"Running", "Disposable", "RecreateRoot", "Delete"}) {
		t.Fatalf("unexpected defaults for Image reference: %+v", got)
	}
	if _, err := PlanLifecycleMigration("", [][]byte{before}, [][]byte{proposed}); err == nil {
		t.Fatal("expected rejection of missing Image")
	}
}

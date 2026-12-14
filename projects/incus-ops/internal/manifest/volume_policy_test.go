package manifest

import (
	"strings"
	"testing"
)

// TestStorageVolumeDeletionPolicy pins the version gate: v1alpha1 keeps the
// Retain default and rejects an explicit Delete, v1alpha3 defaults to Delete.
func TestStorageVolumeDeletionPolicy(t *testing.T) {
	cases := []struct {
		name       string
		apiVersion string
		policy     string
		want       string
		invalid    bool
	}{
		{name: "v1alpha1 default is Retain", apiVersion: Version, want: "Retain"},
		{name: "v1alpha1 explicit Retain", apiVersion: Version, policy: `deletionPolicy: "Retain"`, want: "Retain"},
		{name: "v1alpha1 explicit Delete is rejected", apiVersion: Version, policy: `deletionPolicy: "Delete"`, invalid: true},
		{name: "v1alpha1 unknown policy is rejected", apiVersion: Version, policy: `deletionPolicy: "Maybe"`, invalid: true},
		{name: "v1alpha3 default is Delete", apiVersion: LifecycleVersion, want: "Delete"},
		{name: "v1alpha3 explicit Delete", apiVersion: LifecycleVersion, policy: `deletionPolicy: "Delete"`, want: "Delete"},
		{name: "v1alpha3 explicit Retain", apiVersion: LifecycleVersion, policy: `deletionPolicy: "Retain"`, want: "Retain"},
		{name: "v1alpha3 unknown policy is rejected", apiVersion: LifecycleVersion, policy: `deletionPolicy: "Maybe"`, invalid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := "pool: local"
			if tc.policy != "" {
				spec += ", " + tc.policy
			}
			set, err := Decode("project", strings.NewReader(`
apiVersion: `+tc.apiVersion+`
kind: StorageVolume
metadata: {name: data}
spec: {`+spec+`}
`))
			if tc.invalid {
				if err == nil {
					t.Fatal("invalid StorageVolume deletionPolicy was accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(set.StorageVolumes) != 1 || set.StorageVolumes[0].Spec.DeletionPolicy != tc.want {
				t.Fatalf("deletionPolicy = %q, want %q", set.StorageVolumes[0].Spec.DeletionPolicy, tc.want)
			}
		})
	}
}

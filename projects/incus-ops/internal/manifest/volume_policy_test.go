package manifest

import (
	"strings"
	"testing"
)

func TestStorageVolumeDeletionPolicy(t *testing.T) {
	cases := []struct {
		name    string
		policy  string
		want    string
		invalid bool
	}{
		{name: "default is Delete", want: "Delete"},
		{name: "explicit Delete", policy: `deletionPolicy: "Delete"`, want: "Delete"},
		{name: "explicit Retain", policy: `deletionPolicy: "Retain"`, want: "Retain"},
		{name: "unknown policy is rejected", policy: `deletionPolicy: "Maybe"`, invalid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := "pool: local"
			if tc.policy != "" {
				spec += ", " + tc.policy
			}
			set, err := Decode("project", strings.NewReader(`
apiVersion: incus-ops.io/v1alpha1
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

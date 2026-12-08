package manifest

import (
	"strings"
	"testing"
)

func TestStorageVolumeInitialUIDAndGIDValidation(t *testing.T) {
	valid := `
apiVersion: incus-ops.io/v1alpha1
kind: StorageVolume
metadata: { name: app-data, project: prod }
spec:
  pool: local
  incus:
    config:
      size: 2GiB
      initial.uid: "1000"
      initial.gid: "1000"
`
	set, err := Decode("prod", strings.NewReader(valid))
	if err != nil {
		t.Fatalf("expected valid StorageVolume with initial.uid/initial.gid, got %v", err)
	}
	cfg := *set.StorageVolumes[0].Spec.Incus.Config
	if cfg["initial.uid"] != "1000" || cfg["initial.gid"] != "1000" {
		t.Fatalf("unexpected volume config: %+v", cfg)
	}
	payload := set.StorageVolumes[0].Spec.Incus.CreatePayload("app-data")
	if payload.Config["initial.uid"] != "1000" || payload.Config["initial.gid"] != "1000" {
		t.Fatalf("CreatePayload dropped initial.uid/initial.gid: %+v", payload.Config)
	}

	// Zero (root) is also a valid canonical numeric ID.
	zero := strings.ReplaceAll(valid, `"1000"`, `"0"`)
	if _, err := Decode("prod", strings.NewReader(zero)); err != nil {
		t.Fatalf("expected 0 to be accepted for initial.uid/gid, got %v", err)
	}

	for name, badVal := range map[string]string{
		"negative":         `"-1"`,
		"leading zero":     `"01000"`,
		"non-numeric":      `"nobody"`,
		"overflow":         `"4294967296"`,
		"invalid sentinel": `"4294967295"`,
		"empty":            `""`,
	} {
		doc := strings.Replace(valid, `initial.uid: "1000"`, `initial.uid: `+badVal, 1)
		if _, err := Decode("prod", strings.NewReader(doc)); err == nil {
			t.Fatalf("expected %s initial.uid (%s) to be rejected", name, badVal)
		}
		docGid := strings.Replace(valid, `initial.gid: "1000"`, `initial.gid: `+badVal, 1)
		if _, err := Decode("prod", strings.NewReader(docGid)); err == nil {
			t.Fatalf("expected %s initial.gid (%s) to be rejected", name, badVal)
		}
	}
}

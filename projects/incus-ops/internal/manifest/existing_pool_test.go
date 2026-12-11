package manifest

import (
	"strings"
	"testing"
)

func TestStoragePoolDeclaresAnExistingPoolOfAnotherWriter(t *testing.T) {
	const pool = `apiVersion: incus-ops.io/v1alpha1
kind: StoragePool
metadata: {name: local}
spec:
  existing: true
  incus: {driver: dir}
`
	set, err := Decode("lab", strings.NewReader(pool))
	if err != nil {
		t.Fatal(err)
	}
	if len(set.StoragePools) != 1 || !set.StoragePools[0].Spec.Existing || set.StoragePools[0].Spec.DeletionPolicy != "Retain" {
		t.Fatalf("pools: %+v", set.StoragePools)
	}
}

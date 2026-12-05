package manifest

import (
	"strings"
	"testing"
)

func TestManifestsExcludeManagementNamespace(t *testing.T) {
	tests := map[string]string{
		"instance": `{apiVersion: "incus-ops.io/v1alpha1", kind: "Instance", metadata: {name: "ops-fixture"}, spec: {incus: {type: "container"}}}`,
		"volume":   `{apiVersion: "incus-ops.io/v1alpha1", kind: "StorageVolume", metadata: {name: "OPS-fixture"}, spec: {pool: "local"}}`,
		"mount": `{apiVersion: "incus-ops.io/v1alpha1", kind: "Instance", metadata: {name: "workload"}, spec: {incus: {
		  type: "container", devices: {data: {type: "disk", pool: "local", source: "ops-fixture", path: "/data"}},
		}}}`,
		"profile": `{apiVersion: "incus-ops.io/v1alpha1", kind: "Instance", metadata: {name: "workload"}, spec: {incus: {
		  type: "container", profiles: ["ops-fixture"],
		}}}`,
		"dependency": `{apiVersion: "incus-ops.io/v1alpha1", kind: "Instance", metadata: {name: "workload"}, spec: {
		  incus: {type: "container"}, dependsOn: [{kind: "StorageVolume", name: "ops-fixture", pool: "local"}],
		}}`,
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Decode("fixture", strings.NewReader(input)); err == nil {
				t.Fatal("management namespace accepted in a workload manifest")
			}
		})
	}
}

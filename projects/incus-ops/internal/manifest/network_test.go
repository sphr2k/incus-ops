package manifest

import (
	"encoding/json"
	"strings"
	"testing"
)

const networkFixture = `
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: fixture, project: example}
spec:
  networkRef: {name: services}
  ipv4Address: 10.1.2.3
  incus:
    type: container
`

func TestNetworkReferenceNamesANativeNetworkAndSurvivesSnapshot(t *testing.T) {
	set, err := Decode("", strings.NewReader(networkFixture))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	set, err = DecodeSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	instance := set.Instances[0]
	if instance.Spec.Incus.Devices != nil {
		t.Fatal("snapshot materialized the NIC")
	}
	nic := (*instance.Spec.WithNetwork().Devices)["eth0"]
	if nic["network"] != "services" || nic["type"] != "nic" || nic["ipv4.address"] != "10.1.2.3" {
		t.Fatalf("unexpected native NIC: %v", nic)
	}
}

// Projects, pools and networks belong to OpenTofu. Git manifests cannot
// declare them; a journal snapshot of an earlier release that still carries
// them stays readable.
func TestInfrastructureKindsAreRejectedInGitAndSkippedInTheJournal(t *testing.T) {
	documents := map[string]string{
		"Project":     "apiVersion: incus-ops.io/v1alpha1\nkind: Project\nmetadata: {name: example}\nspec: {incus: {config: {features.images: \"true\"}}}\n",
		"StoragePool": "apiVersion: incus-ops.io/v1alpha1\nkind: StoragePool\nmetadata: {name: local}\nspec: {incus: {driver: dir}}\n",
		"Network":     "apiVersion: incus-ops.io/v1alpha1\nkind: Network\nmetadata: {name: services}\nspec: {type: bridge}\n",
	}
	set, err := Decode("", strings.NewReader(networkFixture))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	for kind, document := range documents {
		if _, err := Decode("", strings.NewReader(networkFixture+"---\n"+document)); err == nil || !strings.Contains(err.Error(), "OpenTofu") {
			t.Fatalf("%s accepted in Git: %v", kind, err)
		}
		var env snapshotEnvelope
		if err := json.Unmarshal(snapshot, &env); err != nil {
			t.Fatal(err)
		}
		legacy, err := json.Marshal(map[string]any{"apiVersion": "incus-ops.io/v1alpha1", "kind": kind,
			"metadata": map[string]any{"name": "legacy"}, "spec": map[string]any{"type": "bridge", "incus": map[string]any{"driver": "dir"}}})
		if err != nil {
			t.Fatal(err)
		}
		env.Resources = append(env.Resources, legacy)
		data, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecodeSnapshot(data)
		if err != nil || len(decoded.Instances) != 1 {
			t.Fatalf("journal snapshot with a %s: %v", kind, err)
		}
	}
}

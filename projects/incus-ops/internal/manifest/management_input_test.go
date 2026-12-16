package manifest

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"
	"testing"
)

// scheme1Golden is the identity of scheme 1 for managementRoleManifests(a…a)
// under the fixed credentials layout (ADR-044). It is a declared break: the
// legacy credential declarations, which earlier releases hashed, are removed
// without a handoff, so releases before this one cannot hand off into it. The
// value changes only with the scheme-1 input itself.
const scheme1Golden = "6f2e308facbf7643fe354a1d13a2a45814939f88e08694a9aa6e6bc8b74a79c2"

func decodeManagement(t *testing.T, doc string) Set {
	t.Helper()
	set, err := Decode("project", strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func identityOf(t *testing.T, set Set, scheme int) string {
	t.Helper()
	id, err := set.ManagementIdentityOf(scheme)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPreviousIdentitySchemeIsStable(t *testing.T) {
	set := decodeManagement(t, managementRoleManifests(strings.Repeat("a", 64)))
	if got := identityOf(t, set, PreviousManagementIdentityScheme); got != scheme1Golden {
		t.Fatalf("scheme 1 identity = %s, want %s", got, scheme1Golden)
	}
	if scheme, ok := set.MatchManagementIdentity(scheme1Golden); !ok || scheme != PreviousManagementIdentityScheme {
		t.Fatalf("previous-scheme identity not accepted: %d %v", scheme, ok)
	}
}

func TestManagementIdentityIgnoresReleaseDerivedDefaults(t *testing.T) {
	set := decodeManagement(t, managementRoleManifests(strings.Repeat("a", 64)))
	current := identityOf(t, set, ManagementIdentityScheme)
	decoded := identityOf(t, set, PreviousManagementIdentityScheme)
	// A later release derives another key and changes a default.
	for i := range set.Instances {
		cfg := maps.Clone(*set.Instances[i].Spec.Incus.Config)
		cfg["boot.autostart"] = "false"
		cfg["limits.processes"] = "1000"
		set.Instances[i].Spec.Incus.Config = &cfg
	}
	if got := identityOf(t, set, ManagementIdentityScheme); got != current {
		t.Fatal("release-derived configuration changed the authored identity")
	}
	if identityOf(t, set, PreviousManagementIdentityScheme) == decoded {
		t.Fatal("fixture did not change the decoded configuration")
	}
}

func TestManagementIdentityBindsAuthoredInputAndRelease(t *testing.T) {
	base := managementRoleManifests(strings.Repeat("a", 64))
	id := identityOf(t, decodeManagement(t, base), ManagementIdentityScheme)
	same := map[string]string{
		"formatting":      strings.Replace(base, "storagePool: local\n", "storagePool: \"local\"\n", 2),
		"status consumer": strings.Replace(base, "  brokerProviders: [doppler]\n", "  brokerProviders: [doppler]\n  statusConsumerRef: {name: reader}\n", 1),
	}
	for name, doc := range same {
		if got := identityOf(t, decodeManagement(t, doc+readerInstance), ManagementIdentityScheme); got != id {
			t.Errorf("%s changed the identity", name)
		}
	}
	changed := map[string]string{
		"release": managementRoleManifests(strings.Repeat("b", 64)),
		"config": strings.Replace(base, "      oci.entrypoint: /ko-app/incus-ops broker run\n",
			"      oci.entrypoint: /ko-app/incus-ops broker run\n      limits.cpu: \"2\"\n", 1),
		"provider": strings.Replace(base, "doppler: {project: fixture, config: dev}", "doppler: {project: fixture, config: prd}", 1),
	}
	for name, doc := range changed {
		if got := identityOf(t, decodeManagement(t, doc), ManagementIdentityScheme); got == id {
			t.Errorf("%s change kept the identity", name)
		}
	}
}

const readerInstance = `
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: reader}
spec:
  source:
    oci: {registry: "https://ghcr.io", repository: "example/reader", digest: "sha256:` + "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" + `"}
  storagePool: local
  powerState: Running
  incus:
    type: container
    architecture: x86_64
`

func TestWorkloadHostPortsKeepManagementIdentity(t *testing.T) {
	base := managementRoleManifests(strings.Repeat("a", 64))
	current := identityOf(t, decodeManagement(t, base+readerInstance), ManagementIdentityScheme)
	workload := strings.Replace(readerInstance, "  storagePool: local\n",
		"  storagePool: local\n  networkRef: {name: services}\n  ipv4Address: 10.0.0.5\n  hostPorts: [{protocol: tcp, hostPort: 443, port: 8443, nat: true, hostAddress: 192.0.2.10}]\n", 1)
	if workload == readerInstance {
		t.Fatal("fixture did not add hostPorts")
	}
	if got := identityOf(t, decodeManagement(t, base+workload), ManagementIdentityScheme); got != current {
		t.Fatal("workload hostPorts changed the management identity")
	}
}

func TestSnapshotCarriesTheAuthoredIdentity(t *testing.T) {
	set := decodeManagement(t, managementRoleManifests(strings.Repeat("a", 64)))
	current := identityOf(t, set, ManagementIdentityScheme)
	data, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DecodeSnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	if got := identityOf(t, restored, ManagementIdentityScheme); got != current {
		t.Fatal("snapshot changed the authored identity")
	}
	again, err := EncodeSnapshot(restored)
	if err != nil || !bytes.Equal(again, data) {
		t.Fatalf("snapshot is not stable across a round trip: %v", err)
	}

	// Snapshots of releases before scheme 2 have no authored input. They
	// still reproduce the previous scheme.
	var env map[string]json.RawMessage
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatal(err)
	}
	delete(env, "managementInput")
	legacyData, _ := json.Marshal(env)
	legacy, err := DecodeSnapshot(legacyData)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.ManagementIdentity(); err == nil {
		t.Fatal("legacy snapshot produced an authored identity")
	}
	if scheme, ok := legacy.MatchManagementIdentity(scheme1Golden); !ok || scheme != PreviousManagementIdentityScheme {
		t.Fatal("legacy snapshot lost the previous-scheme identity")
	}

	// The authored input is bounded like the rest of the snapshot.
	env["managementInput"] = json.RawMessage(`{"scheme":3,"incusOps":{"name":"x","spec":{}},"roles":[],"release":{}}`)
	badData, _ := json.Marshal(env)
	if _, err := DecodeSnapshot(badData); err == nil {
		t.Fatal("snapshot with an invalid management input accepted")
	}
}

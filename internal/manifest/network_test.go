package manifest

import (
	"bytes"
	"strings"
	"testing"
)

func TestNetworkReferenceValidation(t *testing.T) {
	for _, test := range []struct {
		name, file, before, after string
	}{
		{"scalar", "management.yaml", "{kind: Network, name: metrics-net}", "metrics-net"},
		{"dangling", "management.yaml", "name: metrics-net}", "name: missing}"},
		{"wrong-scope", "project.yaml", "features.networks: \"false\"\n      restricted.networks.access: metrics-net", `features.networks: "true"`},
		{"blocked-by-access", "project.yaml", "restricted.networks.access: metrics-net", "restricted.networks.access: other"},
		{"local-bridge", "network.yaml", "project: default", "project: monitoring"},
		{"external-config", "network.yaml", "  incus:\n", "  managementPolicy: External\n  incus:\n"},
		{"uplink", "network.yaml", `ipv4.nat: "true"`, "bridge.external_interfaces: eth1"},
		{"wrong-family", "network.yaml", "ipv4.address: auto", "ipv4.address: fd00::1/64"},
		{"fixed-without-subnet", "management.yaml", "name: metrics-net}", "name: metrics-net, ipv4Address: 10.1.1.10}"},
	} {
		t.Run(test.name, func(t *testing.T) {
			inputs := monitoringManifests(t, false, func(file string, data []byte) []byte {
				if file == test.file {
					if !bytes.Contains(data, []byte(test.before)) {
						t.Fatalf("missing fixture field %q", test.before)
					}
					return bytes.ReplaceAll(data, []byte(test.before), []byte(test.after))
				}
				return data
			})
			if _, err := Decode("", inputs...); err == nil {
				t.Fatal("invalid Network declaration or reference was accepted")
			}
		})
	}
}

func TestBootstrapKeepsLegacySnapshotsAndRequiresDeclaredNetworks(t *testing.T) {
	set, err := Decode("", monitoringManifests(t, false, func(file string, data []byte) []byte {
		if file == "management.yaml" {
			return bytes.ReplaceAll(data, []byte("  networkRef: {kind: Network, name: metrics-net}\n"), nil)
		}
		return data
	})...)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DecodeSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restored.PlanBootstrap(true); err == nil || !strings.Contains(err.Error(), "Network reference") {
		t.Fatalf("bootstrap must require declared management networks, got %v", err)
	}
}

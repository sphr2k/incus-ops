package manifest

import (
	"strings"
	"testing"
)

const networkFixture = `
apiVersion: incus-ops.io/v1alpha1
kind: Network
metadata: {name: services}
spec:
  type: bridge
  config:
    ipv4.address: auto
    ipv6.address: none
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: fixture, project: example}
spec:
  networkRef: {kind: Network, name: services}
  ipv4Address: 10.1.2.3
  incus:
    type: container
`

func TestNetworkReferenceSurvivesSnapshotWithoutPersistingNativeDevice(t *testing.T) {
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
	network := set.Networks[0]
	if network.Metadata.Project != "" || network.Spec.Project != "default" || len(set.Networks) != 1 {
		t.Fatal("snapshot lost the declared and effective Network scope")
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

func TestRejectInvalidNetworkDeclarations(t *testing.T) {
	for name, input := range map[string]string{
		"scalar":                           strings.Replace(networkFixture, "{kind: Network, name: services}", "services", 1),
		"dangling":                         strings.Replace(networkFixture, "{kind: Network, name: services}", "{kind: Network, name: other}", 1),
		"project on metadata":              strings.Replace(networkFixture, "{name: services}", "{name: services, project: example}", 1),
		"project-local bridge":             strings.Replace(networkFixture, "type: bridge", "type: bridge\n  project: example", 1),
		"forbidden uplink option":          strings.Replace(networkFixture, "ipv4.address: auto", "bridge.external_interfaces: eth0", 1),
		"external type creates host links": strings.Replace(networkFixture, "type: bridge", "type: macvlan", 1),
		"invalid ip family":                strings.Replace(networkFixture, "10.1.2.3", "2001:db8::1", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Decode("", strings.NewReader(input)); err == nil {
				t.Fatal("invalid Network declaration was accepted")
			}
		})
	}
}

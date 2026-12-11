package manifest

import (
	"maps"
	"strings"
	"testing"
)

const hostPortNetwork = `---
apiVersion: incus-ops.io/v1alpha1
kind: Network
metadata: {name: services}
spec: {type: bridge, existing: true}
`

func TestHostPortsBecomeLoopbackProxyDevices(t *testing.T) {
	const ports = `networkRef: {kind: "Network", name: "services"},
    hostPorts: [
      {protocol: "tcp", hostPort: 443, port: 8443},
      {protocol: "udp", hostPort: 443, port: 8443},
      {protocol: "udp", hostPort: 8443, port: 8443},
    ],`
	set, err := Decode("demo-project", strings.NewReader(hostPortNetwork+instanceFixture("", ports)))
	if err != nil {
		t.Fatal(err)
	}
	devices := *set.Instances[0].Spec.WithNetwork().Devices
	want := map[string]map[string]string{
		"hostport-tcp-443":  {"type": "proxy", "listen": "tcp:0.0.0.0:443", "connect": "tcp:127.0.0.1:8443"},
		"hostport-udp-443":  {"type": "proxy", "listen": "udp:0.0.0.0:443", "connect": "udp:127.0.0.1:8443"},
		"hostport-udp-8443": {"type": "proxy", "listen": "udp:0.0.0.0:8443", "connect": "udp:127.0.0.1:8443"},
	}
	for name, device := range want {
		if !maps.Equal(devices[name], device) {
			t.Fatalf("%s: %v", name, devices[name])
		}
	}
	if devices["eth0"]["type"] != "nic" || len(devices) != len(want)+1 {
		t.Fatalf("devices: %v", devices)
	}

	for name, fields := range map[string]string{
		"no network":     `hostPorts: [{protocol: "tcp", hostPort: 443, port: 8443}],`,
		"protocol":       `networkRef: {kind: "Network", name: "services"}, hostPorts: [{protocol: "sctp", hostPort: 443, port: 8443}],`,
		"zero host port": `networkRef: {kind: "Network", name: "services"}, hostPorts: [{protocol: "tcp", hostPort: 0, port: 8443}],`,
		"zero port":      `networkRef: {kind: "Network", name: "services"}, hostPorts: [{protocol: "tcp", hostPort: 443, port: 0}],`,
		"duplicate":      `networkRef: {kind: "Network", name: "services"}, hostPorts: [{protocol: "tcp", hostPort: 443, port: 8443}, {protocol: "tcp", hostPort: 443, port: 9443}],`,
	} {
		if _, err := Decode("demo-project", strings.NewReader(hostPortNetwork+instanceFixture("", fields))); err == nil || !strings.Contains(err.Error(), "hostPorts") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestHostPortsNeedTheProjectToAllowProxyDevices(t *testing.T) {
	manifests := func(proxy string) string {
		return `---
apiVersion: incus-ops.io/v1alpha1
kind: Project
metadata: {name: demo-project}
spec:
  incus:
    config: {restricted.networks.access: services` + proxy + `}
` + hostPortNetwork + instanceFixture("", `networkRef: {kind: "Network", name: "services"}, hostPorts: [{protocol: "tcp", hostPort: 443, port: 8443}],`)
	}
	if _, err := Decode("", strings.NewReader(manifests(""))); err == nil || !strings.Contains(err.Error(), "restricted.devices.proxy") {
		t.Fatalf("project without proxy devices: %v", err)
	}
	if _, err := Decode("", strings.NewReader(manifests(`, restricted.devices.proxy: allow`))); err != nil {
		t.Fatal(err)
	}
}

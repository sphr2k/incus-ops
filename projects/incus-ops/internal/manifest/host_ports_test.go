package manifest

import (
	"maps"
	"strings"
	"testing"
)

func TestHostPortsBecomeLoopbackProxyDevices(t *testing.T) {
	const ports = `networkRef: {kind: "Network", name: "services"},
    hostPorts: [
      {protocol: "tcp", hostPort: 443, port: 8443},
      {protocol: "udp", hostPort: 443, port: 8443},
      {protocol: "udp", hostPort: 8443, port: 8443},
    ],`
	set, err := Decode("demo-project", strings.NewReader(instanceFixture("", ports)))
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
		if _, err := Decode("demo-project", strings.NewReader(instanceFixture("", fields))); err == nil || !strings.Contains(err.Error(), "hostPorts") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestHostPortNATAndHostAddressDevices(t *testing.T) {
	const ports = `networkRef: {kind: "Network", name: "services"}, ipv4Address: "10.0.0.5",
    hostPorts: [
      {protocol: "tcp", hostPort: 443, port: 8443, nat: true},
      {protocol: "udp", hostPort: 443, port: 8443, hostAddress: "192.0.2.10"},
      {protocol: "tcp", hostPort: 80, port: 8080, nat: true, hostAddress: "192.0.2.10"},
    ],`
	set, err := Decode("demo-project", strings.NewReader(instanceFixture("", ports)))
	if err != nil {
		t.Fatal(err)
	}
	devices := *set.Instances[0].Spec.WithNetwork().Devices
	want := map[string]map[string]string{
		"hostport-tcp-443": {"type": "proxy", "nat": "true", "listen": "tcp:0.0.0.0:443", "connect": "tcp:10.0.0.5:8443"},
		"hostport-udp-443": {"type": "proxy", "listen": "udp:192.0.2.10:443", "connect": "udp:127.0.0.1:8443"},
		"hostport-tcp-80":  {"type": "proxy", "nat": "true", "listen": "tcp:192.0.2.10:80", "connect": "tcp:10.0.0.5:8080"},
	}
	for name, device := range want {
		if !maps.Equal(devices[name], device) {
			t.Fatalf("%s: %v", name, devices[name])
		}
	}
	if len(devices) != len(want)+1 {
		t.Fatalf("devices: %v", devices)
	}
}

func TestHostPortNATAndHostAddressValidation(t *testing.T) {
	const network = `networkRef: {kind: "Network", name: "services"}, `
	for name, tc := range map[string]struct {
		fields string
		want   string
	}{
		"nat without address":      {network + `hostPorts: [{protocol: "tcp", hostPort: 443, port: 8443, nat: true}],`, "hostPorts[443/tcp]: nat needs ipv4Address on the instance"},
		"host address with port":   {network + `ipv4Address: "10.0.0.5", hostPorts: [{protocol: "tcp", hostPort: 443, port: 8443, hostAddress: "192.0.2.10:443"}],`, "hostPorts[443/tcp]: hostAddress needs a plain IPv4 address"},
		"host address IPv6":        {network + `ipv4Address: "10.0.0.5", hostPorts: [{protocol: "udp", hostPort: 443, port: 8443, hostAddress: "::1"}],`, "hostPorts[443/udp]: hostAddress needs a plain IPv4 address"},
		"host address hostname":    {network + `ipv4Address: "10.0.0.5", hostPorts: [{protocol: "tcp", hostPort: 443, port: 8443, hostAddress: "example.com"}],`, "hostPorts[443/tcp]: hostAddress needs a plain IPv4 address"},
		"host address mapped IPv6": {network + `ipv4Address: "10.0.0.5", hostPorts: [{protocol: "tcp", hostPort: 443, port: 8443, hostAddress: "::ffff:192.0.2.10"}],`, "hostPorts[443/tcp]: hostAddress needs a plain IPv4 address"},
	} {
		_, err := Decode("demo-project", strings.NewReader(instanceFixture("", tc.fields)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: %v", name, err)
		}
	}

	accepted := network + `ipv4Address: "10.0.0.5", hostPorts: [{protocol: "tcp", hostPort: 443, port: 8443, nat: true, hostAddress: "192.0.2.10"}],`
	if _, err := Decode("demo-project", strings.NewReader(instanceFixture("", accepted))); err != nil {
		t.Fatal(err)
	}
}

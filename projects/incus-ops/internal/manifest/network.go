package manifest

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"strconv"
	"strings"

	"github.com/lxc/incus/v7/shared/api"
)

type NetworkReference struct {
	Kind Kind   `json:"kind"`
	Name string `json:"name"`
}

func (ref NetworkReference) valid() bool {
	// The name is a native Incus network; OpenTofu provisions it. The kind
	// is optional and only Network.
	return (ref.Kind == "" || ref.Kind == NetworkKind) && validName(ref.Name) && !ManagementName(ref.Name)
}

// applyDefaultNetwork gives every workload Instance without a networkRef the
// deployment's default network. The management roles keep their own.
func (set *Set) applyDefaultNetwork() {
	if set.IncusOps == nil || set.IncusOps.Spec.DefaultNetwork == "" {
		return
	}
	spec := set.IncusOps.Spec
	for i := range set.Instances {
		instance := &set.Instances[i]
		role := instance.Metadata.Project == set.IncusOps.Metadata.Project &&
			(instance.Metadata.Name == spec.ReconcilerRef.Name || instance.Metadata.Name == spec.BrokerRef.Name)
		if instance.Spec.NetworkRef == nil && !role {
			instance.Spec.NetworkRef = &NetworkReference{Kind: NetworkKind, Name: spec.DefaultNetwork}
		}
	}
}

// validateNetworks checks network use. Networks belong to OpenTofu: an
// Instance networkRef names a native network that is verified live.
func (set Set) validateNetworks() error {
	for _, instance := range set.Instances {
		spec := instance.Spec
		if spec.Health != nil && spec.Health.Mode == "TCP" && spec.NetworkRef == nil {
			return invalidDeclaration(InstanceKind, instance.Metadata, errors.New("TCP health requires a port and a private static IPv4 address on a managed network"))
		}
		if spec.NetworkRef == nil && (len(spec.HostPorts) != 0 || spec.IPv4Address != "" || spec.IPv6Address != "") {
			return invalidDeclaration(InstanceKind, instance.Metadata, errors.New("hostPorts and instance addresses require a networkRef or IncusOps.spec.defaultNetwork"))
		}
		if err := spec.validateNetworkAttachment(); err != nil {
			return invalidDeclaration(InstanceKind, instance.Metadata, err)
		}
	}
	return nil
}

// HostPort publishes one port of a container on the IPv4 address of the host
// it runs on (hostAddress, default every address). By default the traffic
// arrives on the container's loopback through a forkproxy process. With nat
// the traffic goes to the instance's ipv4Address through nftables DNAT, which
// does not depend on a proxy process of incusd.
type HostPort struct {
	Protocol    string `json:"protocol"`
	HostPort    uint16 `json:"hostPort"`
	Port        uint16 `json:"port"`
	HostAddress string `json:"hostAddress,omitempty"`
	NAT         bool   `json:"nat,omitempty"`
}

const hostPortPrefix = "hostport-"

// device renders the proxy device. instanceAddress is the instance's reserved
// IPv4 address; only nat connects to it.
func (p HostPort) device(instanceAddress string) (string, map[string]string) {
	port := strconv.Itoa(int(p.HostPort))
	listen := p.HostAddress
	if listen == "" {
		listen = "0.0.0.0"
	}
	connect := "127.0.0.1"
	device := map[string]string{"type": "proxy"}
	if p.NAT {
		connect = instanceAddress
		device["nat"] = "true"
	}
	device["listen"] = p.Protocol + ":" + listen + ":" + port
	device["connect"] = p.Protocol + ":" + connect + ":" + strconv.Itoa(int(p.Port))
	return hostPortPrefix + p.Protocol + "-" + port, device
}

func (spec InstanceSpec) validateHostPorts() error {
	if len(spec.HostPorts) == 0 {
		return nil
	}
	if spec.Incus.Type != api.InstanceTypeContainer {
		return errors.New("hostPorts require a container")
	}
	seen := make(map[string]bool, len(spec.HostPorts))
	for _, port := range spec.HostPorts {
		name, _ := port.device(spec.IPv4Address)
		if (port.Protocol != "tcp" && port.Protocol != "udp") || port.HostPort == 0 || port.Port == 0 || seen[name] {
			return errors.New("hostPorts need protocol tcp or udp, nonzero ports and a unique host port per protocol")
		}
		seen[name] = true
		if port.HostAddress != "" {
			if addr, err := netip.ParseAddr(port.HostAddress); err != nil || !addr.Is4() {
				return fmt.Errorf("hostPorts[%d/%s]: hostAddress needs a plain IPv4 address", port.HostPort, port.Protocol)
			}
		}
		if port.NAT && spec.IPv4Address == "" {
			return fmt.Errorf("hostPorts[%d/%s]: nat needs ipv4Address on the instance", port.HostPort, port.Protocol)
		}
	}
	if spec.Incus.Devices != nil {
		for name := range *spec.Incus.Devices {
			if strings.HasPrefix(name, hostPortPrefix) {
				return errors.New("hostPorts reserve the hostport- device names")
			}
		}
	}
	return nil
}

// WithNetwork produces native device intent without storing it in the manifest
// or journal snapshot. The normalized instance has already reserved eth0.
func (spec InstanceSpec) WithNetwork() InstanceFields {
	fields := spec.Incus
	if spec.NetworkRef == nil {
		return fields
	}
	devices := make(map[string]map[string]string)
	if fields.Devices != nil {
		maps.Copy(devices, *fields.Devices)
	}
	nic := map[string]string{"type": "nic", "network": spec.NetworkRef.Name, "name": "eth0"}
	if spec.IPv4Address != "" {
		nic["ipv4.address"] = spec.IPv4Address
	}
	if spec.IPv6Address != "" {
		nic["ipv6.address"] = spec.IPv6Address
	}
	devices["eth0"] = nic
	for _, port := range spec.HostPorts {
		name, device := port.device(spec.IPv4Address)
		devices[name] = device
	}
	fields.Devices = &devices
	return fields
}

func (spec InstanceSpec) validateNetworkAttachment() error {
	if spec.NetworkRef == nil {
		// Addresses without a networkRef refer to the default network; the
		// set checks that one applies.
		return nil
	}
	if !spec.NetworkRef.valid() {
		return errors.New("networkRef requires kind Network and a valid name")
	}
	if spec.Incus.Devices != nil {
		if _, exists := (*spec.Incus.Devices)["eth0"]; exists {
			return errors.New("networkRef reserves the eth0 device")
		}
	}
	for i, value := range []string{spec.IPv4Address, spec.IPv6Address} {
		if value == "" {
			continue
		}
		addr, err := netip.ParseAddr(value)
		if err != nil || addr.Is4() != (i == 0) || addr.Is4In6() || addr.Zone() != "" || addr.IsUnspecified() || addr.IsMulticast() {
			return errors.New("invalid instance address reservation")
		}
	}
	return nil
}

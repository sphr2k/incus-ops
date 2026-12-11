package manifest

import (
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/lxc/incus/v7/shared/api"
)

type Network Object[NetworkSpec]

type NetworkReference struct {
	Kind Kind   `json:"kind"`
	Name string `json:"name"`
}

type NetworkSpec struct {
	Type        string            `json:"type"`
	Project     string            `json:"project,omitempty"`
	Existing    bool              `json:"existing,omitempty"`
	Description string            `json:"description,omitempty"`
	Config      api.ConfigMap     `json:"config,omitempty"`
	UplinkRef   *NetworkReference `json:"uplinkRef,omitempty"`
}

func (ref NetworkReference) valid() bool {
	return ref.Kind == NetworkKind && validName(ref.Name) && !ManagementName(ref.Name)
}

func (spec *NetworkSpec) normalize() error {
	spec.Project = defaultString(spec.Project, api.ProjectDefaultName)
	if !validName(spec.Project) || strings.ContainsRune(spec.Description, 0) || len(spec.Description) > 1024 {
		return errors.New("invalid network project or description")
	}
	switch spec.Type {
	case "bridge", "physical", "macvlan", "sriov":
		if spec.Project != api.ProjectDefaultName {
			return errors.New("this Incus network type requires the default project")
		}
	case "ovn":
	default:
		return errors.New("unsupported Incus network type")
	}
	if spec.Existing {
		if len(spec.Config) != 0 || spec.Description != "" || spec.UplinkRef != nil {
			return errors.New("an existing network declaration may only specify type and project")
		}
		return nil
	}
	switch spec.Type {
	case "bridge":
		if spec.UplinkRef != nil {
			return errors.New("a managed bridge cannot have an uplink reference")
		}
	case "ovn":
		if spec.UplinkRef == nil || !spec.UplinkRef.valid() {
			return errors.New("a managed OVN network requires a Network uplink reference")
		}
	default:
		return errors.New("this Incus network type must reference an existing network")
	}

	if spec.Config == nil {
		spec.Config = make(api.ConfigMap)
	}
	for key, value := range spec.Config {
		if !validNetworkSetting(key, value) {
			return errors.New("invalid or unsupported managed Network configuration")
		}
	}
	// Always request an explicit address policy so a retry can verify what
	// Incus created. Leave DHCP and routing to Incus's native defaults.
	for _, key := range []string{"ipv4.address", "ipv6.address"} {
		if spec.Config[key] == "" {
			spec.Config[key] = "auto"
		}
	}
	return nil
}

func validNetworkSetting(key, value string) bool {
	family, option, ok := strings.Cut(key, ".")
	if !ok || (family != "ipv4" && family != "ipv6") {
		return false
	}
	ipv4 := family == "ipv4"
	switch option {
	case "address":
		if value == "auto" || value == "none" {
			return true
		}
		prefix, err := netip.ParsePrefix(value)
		return err == nil && prefix.Addr().Is4() == ipv4 && !prefix.Addr().Is4In6()
	case "dhcp", "nat":
		return value == "true" || value == "false"
	case "dhcp.ranges":
		for _, span := range strings.Split(value, ",") {
			first, last, ok := strings.Cut(strings.TrimSpace(span), "-")
			start, err1 := netip.ParseAddr(first)
			end, err2 := netip.ParseAddr(last)
			if !ok || err1 != nil || err2 != nil || start.Is4() != ipv4 || end.Is4() != ipv4 ||
				start.Is4In6() || end.Is4In6() || start.Zone() != "" || end.Zone() != "" || start.Compare(end) > 0 {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (network Network) NativeCreate() api.NetworksPost {
	config := maps.Clone(network.Spec.Config)
	if network.Spec.UplinkRef != nil {
		config["network"] = network.Spec.UplinkRef.Name
	}
	return api.NetworksPost{Name: network.Metadata.Name, Type: network.Spec.Type,
		NetworkPut: api.NetworkPut{Description: network.Spec.Description, Config: config}}
}

func (set Set) NetworkIndex() map[string]Network {
	index := make(map[string]Network, len(set.Networks))
	for _, network := range set.Networks {
		index[network.Metadata.Name] = network
	}
	return index
}

func (set Set) validateNetworks() error {
	index := set.NetworkIndex()
	if len(index) != len(set.Networks) {
		return errors.New("duplicate global Network identity")
	}
	for _, network := range set.Networks {
		if ManagementName(network.Metadata.Name) || network.Metadata.Name == "none" {
			return errors.New("Network name is reserved for external management")
		}
		if network.Spec.Project != api.ProjectDefaultName &&
			(set.Project == nil || network.Spec.Project != set.Project.Metadata.Name ||
				set.Project.Spec.Incus.Config["features.networks"] != "true") {
			return errors.New("a project-local Network requires the declared Project with features.networks enabled")
		}
		if ref := network.Spec.UplinkRef; ref != nil {
			uplink, ok := index[ref.Name]
			if !ok || uplink.Spec.Project != api.ProjectDefaultName || (uplink.Spec.Type != "bridge" && uplink.Spec.Type != "physical") {
				return errors.New("OVN uplink must reference a declared default-project bridge or physical Network")
			}
			if network.Spec.Project != api.ProjectDefaultName &&
				!slices.Contains(strings.Split(set.Project.Spec.Incus.Config["restricted.networks.uplinks"], ","), ref.Name) {
				return errors.New("project-local OVN requires explicit access to its uplink")
			}
		}
	}
	for _, instance := range set.Instances {
		ref := instance.Spec.NetworkRef
		if ref == nil {
			continue
		}
		network, ok := index[ref.Name]
		if !ok || !set.networkVisibleTo(network, instance.Metadata.Project) {
			return errors.New("Instance networkRef must resolve to a Network visible in its project")
		}
		if len(instance.Spec.HostPorts) != 0 && set.Project != nil &&
			set.Project.Spec.Incus.Config["restricted.devices.proxy"] != "allow" {
			return errors.New("hostPorts require restricted.devices.proxy: allow on the Project")
		}
	}
	return nil
}

func (set Set) networkVisibleTo(network Network, project string) bool {
	if network.Spec.Project == project {
		return true
	}
	if network.Spec.Project != api.ProjectDefaultName {
		return false
	}
	if set.Project == nil {
		// The external project's effective network scope is checked live.
		return true
	}
	config := set.Project.Spec.Incus.Config
	allowed := strings.Split(config["restricted.networks.access"], ",")
	return slices.Contains(allowed, network.Metadata.Name) ||
		(config["features.networks"] == "false" && config["restricted.networks.access"] == "")
}

// HostPort publishes one port of a container on every IPv4 address of the
// host it runs on. The traffic arrives on the container's loopback.
type HostPort struct {
	Protocol string `json:"protocol"`
	HostPort uint16 `json:"hostPort"`
	Port     uint16 `json:"port"`
}

const hostPortPrefix = "hostport-"

func (p HostPort) device() (string, map[string]string) {
	port := strconv.Itoa(int(p.HostPort))
	return hostPortPrefix + p.Protocol + "-" + port, map[string]string{
		"type":    "proxy",
		"listen":  p.Protocol + ":0.0.0.0:" + port,
		"connect": p.Protocol + ":127.0.0.1:" + strconv.Itoa(int(p.Port)),
	}
}

func (spec InstanceSpec) validateHostPorts() error {
	if len(spec.HostPorts) == 0 {
		return nil
	}
	if spec.NetworkRef == nil || spec.Incus.Type != api.InstanceTypeContainer {
		return errors.New("hostPorts require a container with a networkRef")
	}
	seen := make(map[string]bool, len(spec.HostPorts))
	for _, port := range spec.HostPorts {
		name, _ := port.device()
		if (port.Protocol != "tcp" && port.Protocol != "udp") || port.HostPort == 0 || port.Port == 0 || seen[name] {
			return errors.New("hostPorts need protocol tcp or udp, nonzero ports and a unique host port per protocol")
		}
		seen[name] = true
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
		name, device := port.device()
		devices[name] = device
	}
	fields.Devices = &devices
	return fields
}

func (spec InstanceSpec) validateNetworkAttachment() error {
	if spec.NetworkRef == nil {
		if spec.IPv4Address != "" || spec.IPv6Address != "" {
			return errors.New("instance addresses require a networkRef")
		}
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

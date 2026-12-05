package manifest

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/lxc/incus/v7/shared/api"
)

const (
	ManagedNetwork  = "Managed"
	ExternalNetwork = "External"
	NetworkDevice   = "ops-network"
)

type Network = Object[NetworkSpec]

type NetworkSpec struct {
	ManagementPolicy string        `json:"managementPolicy,omitempty"`
	Incus            NetworkFields `json:"incus"`
}

type NetworkFields struct {
	Type    string        `json:"type"`
	Project string        `json:"project,omitempty"`
	Config  api.ConfigMap `json:"config,omitempty"`
}

type NetworkReference struct {
	Kind        Kind   `json:"kind"`
	Name        string `json:"name"`
	IPv4Address string `json:"ipv4Address,omitempty"`
	IPv6Address string `json:"ipv6Address,omitempty"`
}

func (spec *NetworkSpec) normalize(name string) error {
	native := &spec.Incus
	native.Project = defaultString(native.Project, api.ProjectDefaultName)
	spec.ManagementPolicy = defaultString(spec.ManagementPolicy, ManagedNetwork)
	if name == "none" || !validName(native.Project) {
		return errors.New("invalid native Network name or project")
	}
	switch native.Type {
	case "bridge", "physical", "macvlan", "sriov":
		if native.Project != api.ProjectDefaultName || (native.Type == "bridge" && len(name) > 15) {
			return errors.New("invalid native project or name for Network type")
		}
	case "ovn":
	default:
		return errors.New("unsupported native Network type")
	}
	switch spec.ManagementPolicy {
	case ExternalNetwork:
		if len(native.Config) != 0 {
			return errors.New("an external Network cannot specify native config")
		}
	case ManagedNetwork:
		if native.Type != "bridge" {
			return errors.New("a managed Network requires a bridge in the default project")
		}
		return normalizeBridge(native.Config)
	default:
		return errors.New("Network managementPolicy must be Managed or External")
	}
	return nil
}

func normalizeBridge(config api.ConfigMap) error {
	for key, value := range config {
		switch key {
		case "ipv4.address", "ipv6.address":
			if value == "auto" {
				// The daemon replaces auto with the allocated subnet.
				delete(config, key)
				continue
			}
			if value == "none" {
				continue
			}
			prefix, err := netip.ParsePrefix(value)
			if err != nil || !networkAddressFamily(prefix.Addr(), key[:4]) {
				return errors.New("Network address requires a gateway CIDR, auto or none")
			}
		case "ipv4.nat", "ipv6.nat", "ipv4.dhcp", "ipv6.dhcp", "ipv6.dhcp.stateful":
			if value != "true" && value != "false" {
				return errors.New("Network NAT and DHCP settings require a quoted boolean")
			}
		case "ipv4.dhcp.ranges", "ipv6.dhcp.ranges":
			prefix, _ := netip.ParsePrefix(config[key[:4]+".address"])
			if err := validateDHCPRanges(key[:4], value, prefix); err != nil {
				return err
			}
		case "dns.mode":
			if !slices.Contains([]string{"managed", "dynamic", "none"}, value) {
				return errors.New("invalid Network DNS mode")
			}
		default:
			return errors.New("unsupported managed bridge config field")
		}
	}
	for _, family := range []string{"ipv4", "ipv6"} {
		if config[family+".dhcp.ranges"] != "" &&
			(config[family+".dhcp"] == "false" || (family == "ipv6" && config["ipv6.dhcp.stateful"] != "true")) {
			return errors.New("Network DHCP ranges require active address allocation")
		}
	}
	return nil
}

func validateDHCPRanges(family, value string, subnet netip.Prefix) error {
	for item := range strings.SplitSeq(value, ",") {
		first, last, _ := strings.Cut(strings.TrimSpace(item), "-")
		start, startErr := netip.ParseAddr(first)
		end, endErr := netip.ParseAddr(last)
		if startErr != nil || endErr != nil || !networkAddressFamily(start, family) || !networkAddressFamily(end, family) ||
			start.Compare(end) > 0 || !subnet.Contains(start) || !subnet.Contains(end) ||
			(start.Compare(subnet.Addr()) <= 0 && end.Compare(subnet.Addr()) >= 0) {
			return errors.New("Network DHCP ranges require ordered addresses in the configured subnet outside its gateway")
		}
	}
	return nil
}

func networkAddressFamily(address netip.Addr, family string) bool {
	return address.IsValid() && address.Zone() == "" && !address.Is4In6() &&
		(address.Is4() == (family == "ipv4"))
}

func (ref NetworkReference) validate() error {
	if ref.Kind != NetworkKind || ref.Name == "none" || !validName(ref.Name) {
		return errors.New("networkRef requires kind Network and a valid name")
	}
	for family, value := range map[string]string{"ipv4": ref.IPv4Address, "ipv6": ref.IPv6Address} {
		if value == "" {
			continue
		}
		address, err := netip.ParseAddr(value)
		if err != nil || !networkAddressFamily(address, family) || !address.IsGlobalUnicast() {
			return errors.New("networkRef requires a valid fixed unicast address")
		}
	}
	return nil
}

// NetworkDevices renders an application-layer Network reference into a native NIC.
// The reserved device name prevents conflicting raw device declarations.
func (ref NetworkReference) NetworkDevices(devices *map[string]map[string]string) *map[string]map[string]string {
	result := make(map[string]map[string]string)
	if devices != nil {
		maps.Copy(result, *devices)
	}
	nic := map[string]string{"type": "nic", "network": ref.Name, "name": "eth0"}
	if ref.IPv4Address != "" {
		nic["ipv4.address"] = ref.IPv4Address
	}
	if ref.IPv6Address != "" {
		nic["ipv6.address"] = ref.IPv6Address
	}
	result[NetworkDevice] = nic
	return &result
}

// EffectiveNetworkProject mirrors the scope and access rules of Incus 7.7 for
// managed networks, including default networks explicitly shared to a project.
func EffectiveNetworkProject(project api.Project, name string) (string, bool) {
	config := project.Config
	restricted := config["restricted"] == "true"
	local := config["features.networks"] == "true" && project.Name != api.ProjectDefaultName
	access := config["restricted.networks.access"]
	shared := slices.ContainsFunc(strings.Split(access, ","), func(value string) bool {
		return strings.TrimSpace(value) == name
	})
	if restricted && (config["restricted.devices.nic"] == "block" || (!local && access != "" && !shared)) {
		return "", false
	}
	if local && (!restricted || !shared) {
		return project.Name, true
	}
	return api.ProjectDefaultName, true
}

func (set Set) NetworkReferences() (map[string]Network, error) {
	networks := make(map[string]Network, len(set.Networks))
	for _, network := range set.Networks {
		name, project := network.Metadata.Name, network.Spec.Incus.Project
		if _, exists := networks[name]; exists {
			return nil, errors.New("duplicate global Network identity")
		}
		if project != api.ProjectDefaultName && (set.Project == nil || set.Project.Metadata.Name != project ||
			set.Project.Spec.Incus.Config["features.networks"] != "true") {
			return nil, errors.New("project-local Network requires the declared Project with features.networks enabled")
		}
		networks[name] = network
	}
	for _, instance := range set.Instances {
		ref := instance.Spec.NetworkRef
		if ref == nil {
			continue
		}
		network, exists := networks[ref.Name]
		if !exists {
			return nil, fmt.Errorf("Instance %s references an undeclared Network", instance.Metadata.Name)
		}
		if set.Project != nil {
			project := api.Project{Name: set.Project.Metadata.Name, ProjectPut: api.ProjectPut{Config: set.Project.Spec.Incus.Config}}
			if effective, ok := EffectiveNetworkProject(project, ref.Name); !ok || effective != network.Spec.Incus.Project {
				return nil, fmt.Errorf("Network %s is outside the effective scope of Instance %s", ref.Name, instance.Metadata.Name)
			}
		}
		if (ref.IPv4Address != "" || ref.IPv6Address != "") &&
			network.Spec.Incus.Type != "bridge" && network.Spec.Incus.Type != "ovn" {
			return nil, errors.New("fixed addresses require a bridge or OVN Network")
		}
		if network.Spec.ManagementPolicy == ManagedNetwork {
			if err := ref.validateBridgeAddress(network.Spec.Incus.Config); err != nil {
				return nil, fmt.Errorf("Instance %s: %w", instance.Metadata.Name, err)
			}
		}
	}
	return networks, nil
}

func (ref NetworkReference) validateBridgeAddress(config api.ConfigMap) error {
	for family, value := range map[string]string{"ipv4": ref.IPv4Address, "ipv6": ref.IPv6Address} {
		if value == "" {
			continue
		}
		prefix, _ := netip.ParsePrefix(config[family+".address"])
		address, _ := netip.ParseAddr(value)
		if !prefix.Contains(address) || prefix.Addr() == address || config[family+".dhcp"] == "false" ||
			(family == "ipv6" && config["ipv6.dhcp.stateful"] != "true") {
			return errors.New("fixed bridge address requires a configured subnet and DHCP allocation, distinct from the gateway")
		}
	}
	return nil
}

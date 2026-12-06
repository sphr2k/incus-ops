package observer

import (
	"cmp"
	"net"
	"net/netip"
	"slices"
	"strconv"

	"github.com/lxc/incus/v7/shared/api"
)

type NetworkState string

const (
	NetworkUnknown    NetworkState = ""
	NetworkKnown      NetworkState = "known"
	NetworkNotRunning NetworkState = "not_running"
)

type AttachmentMapping string

const (
	MappingUnknown   AttachmentMapping = "unknown"
	MappingAmbiguous AttachmentMapping = "ambiguous"
	MappingResolved  AttachmentMapping = "resolved"
)

type NetworkObservation struct {
	State       NetworkState
	Attachments []NetworkAttachment
}

type NetworkAttachment struct {
	Device, Network, Project string
	Interface, MAC, Link     string
	Mapping                  AttachmentMapping
	Addresses                []NetworkAddress
}

type NetworkAddress struct {
	Prefix netip.Prefix
	Scope  string
}

func (n NetworkObservation) DeepCopy() NetworkObservation {
	n.Attachments = slices.Clone(n.Attachments)
	for i := range n.Attachments {
		n.Attachments[i].Addresses = slices.Clone(n.Attachments[i].Addresses)
	}
	return n
}

const (
	maxObservedInterfaces = 64
	maxObservedAddresses  = 64
)

func projectNetwork(instance api.Instance, state *api.InstanceState, networkProject func(string) string) NetworkObservation {
	if instance.StatusCode != api.Running {
		return NetworkObservation{State: NetworkNotRunning}
	}
	if state == nil || state.StatusCode != api.Running || state.Network == nil ||
		len(state.Network) > maxObservedInterfaces || len(instance.ExpandedDevices) > maxObservedInterfaces ||
		(instance.Type == string(api.InstanceTypeVM) && len(state.Network) == 0) {
		return NetworkObservation{}
	}

	result := NetworkObservation{State: NetworkKnown}
	matches := make(map[string]int)
	for key, nic := range instance.ExpandedDevices {
		if nic["type"] != "nic" {
			continue
		}
		item := NetworkAttachment{Device: key, Network: nic["network"], Mapping: MappingUnknown}
		if item.Network != "" {
			item.Project = networkProject(item.Network)
		}

		mac := nic["hwaddr"]
		if mac == "" {
			mac = instance.ExpandedConfig["volatile."+key+".hwaddr"]
		}
		name, mapping := matchInterface(state.Network, nic["name"], mac)
		item.Mapping = mapping
		if mapping == MappingResolved {
			iface := state.Network[name]
			addresses, valid := projectAddresses(iface.Addresses)
			if !valid {
				return NetworkObservation{}
			}
			item.Interface, item.MAC, item.Link = name, canonicalMAC(iface.Hwaddr), iface.State
			item.Addresses = addresses
			matches[name]++
		}
		result.Attachments = append(result.Attachments, item)
	}
	for i := range result.Attachments {
		item := &result.Attachments[i]
		if matches[item.Interface] > 1 {
			item.Mapping = MappingAmbiguous
			item.Addresses = nil
		}
	}
	slices.SortFunc(result.Attachments, func(a, b NetworkAttachment) int { return cmp.Compare(a.Device, b.Device) })
	return result
}

func matchInterface(interfaces map[string]api.InstanceStateNetwork, name, hardware string) (string, AttachmentMapping) {
	if name != "" {
		iface, ok := interfaces[name]
		if !ok {
			return "", MappingUnknown
		}
		if hardware != "" && (canonicalMAC(hardware) == "" || canonicalMAC(hardware) != canonicalMAC(iface.Hwaddr)) {
			return "", MappingAmbiguous
		}
		return name, MappingResolved
	}
	mac := canonicalMAC(hardware)
	if mac == "" {
		return "", MappingUnknown
	}
	for candidate, iface := range interfaces {
		if canonicalMAC(iface.Hwaddr) != mac {
			continue
		}
		if name != "" {
			return "", MappingAmbiguous
		}
		name = candidate
	}
	if name == "" {
		return "", MappingUnknown
	}
	return name, MappingResolved
}

func canonicalMAC(value string) string {
	mac, err := net.ParseMAC(value)
	if err != nil {
		return ""
	}
	return mac.String()
}

func projectAddresses(addresses []api.InstanceStateNetworkAddress) ([]NetworkAddress, bool) {
	if len(addresses) > maxObservedAddresses {
		return nil, false
	}
	var result []NetworkAddress
	for _, value := range addresses {
		addr, err := netip.ParseAddr(value.Address)
		bits, maskErr := strconv.Atoi(value.Netmask)
		if err != nil || maskErr != nil || addr.Zone() != "" ||
			(value.Family != "inet" && value.Family != "inet6") || addr.Is4() != (value.Family == "inet") {
			return nil, false
		}
		prefix := netip.PrefixFrom(addr, bits)
		if !prefix.IsValid() {
			return nil, false
		}
		result = append(result, NetworkAddress{Prefix: prefix, Scope: value.Scope})
	}
	slices.SortFunc(result, func(a, b NetworkAddress) int {
		return cmp.Or(a.Prefix.Addr().Compare(b.Prefix.Addr()), cmp.Compare(a.Prefix.Bits(), b.Prefix.Bits()), cmp.Compare(a.Scope, b.Scope))
	})
	return slices.Compact(result), true
}

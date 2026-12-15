package brokercontrol

import (
	"errors"
	"net/netip"
)

// PrivatePort is the default control port for a broker on its management NIC.
const PrivatePort = "7443"

// PrivateControlIP selects the same private address from guest and Incus NIC
// observations. Prefer IPv4 on a dual-stack NIC. Multiple addresses in the
// selected family are ambiguous and cannot identify the control endpoint.
func PrivateControlIP(addresses []netip.Addr) (netip.Addr, error) {
	var ipv4, ipv6 netip.Addr
	var ambiguous4, ambiguous6 bool
	for _, ip := range addresses {
		ip = ip.Unmap()
		if !ip.IsPrivate() || ip.Zone() != "" {
			continue
		}
		if ip.Is4() {
			ambiguous4 = ambiguous4 || (ipv4.IsValid() && ipv4 != ip)
			ipv4 = ip
		} else {
			ambiguous6 = ambiguous6 || (ipv6.IsValid() && ipv6 != ip)
			ipv6 = ip
		}
	}
	if ipv4.IsValid() && !ambiguous4 {
		return ipv4, nil
	}
	if !ipv4.IsValid() && ipv6.IsValid() && !ambiguous6 {
		return ipv6, nil
	}
	return netip.Addr{}, errors.New("broker control requires one private address on the management interface")
}

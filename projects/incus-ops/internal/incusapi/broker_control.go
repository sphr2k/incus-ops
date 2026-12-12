package incusapi

import (
	"context"
	"net"
	"net/netip"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
)

// BrokerControlOrigin observes the private control endpoint of a management
// broker via the authenticated, member-scoped Incus API. It uses the same
// address selection as the broker's listener inside the guest.
func (c *Client) BrokerControlOrigin(ctx context.Context, instance, iface string, owner uuid.UUID) (string, error) {
	if instance == "" || iface == "" || owner == uuid.Nil {
		return "", ErrBootstrapResource
	}
	live, _, err := c.GetInstance(ctx, instance)
	if err != nil {
		return "", err
	}
	if live == nil || live.Name != instance || live.Type != string(api.InstanceTypeContainer) ||
		live.Config[BootstrapOwnerKey] != owner.String() {
		return "", ErrBootstrapResource
	}
	matches := 0
	for _, d := range live.Devices {
		if d["type"] == "nic" && d["name"] == iface && d["network"] != "" {
			matches++
		}
	}
	if matches != 1 {
		return "", ErrBootstrapResource
	}
	state, err := c.GetInstanceState(ctx, instance)
	if err != nil {
		return "", err
	}
	if state == nil || state.StatusCode != api.Running {
		return "", ErrBootstrapResource
	}
	nic := state.Network[iface]
	addresses := make([]netip.Addr, 0, len(nic.Addresses))
	for _, address := range nic.Addresses {
		if ip, err := netip.ParseAddr(address.Address); err == nil {
			addresses = append(addresses, ip)
		}
	}
	ip, err := brokercontrol.PrivateControlIP(addresses)
	if err != nil {
		return "", err
	}
	return "https://" + net.JoinHostPort(ip.String(), brokercontrol.PrivatePort), nil
}

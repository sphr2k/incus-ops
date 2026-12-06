package observer

import (
	"testing"

	"github.com/lxc/incus/v7/shared/api"
)

func TestNetworkProjectionUsesExpandedDevicesAndNativeState(t *testing.T) {
	instance := api.Instance{StatusCode: api.Running, ExpandedDevices: api.DevicesMap{
		"inherited": {"type": "nic", "network": "private"},
		"other":     {"type": "nic", "network": "other", "name": "eth3"},
	}, ExpandedConfig: api.ConfigMap{"volatile.inherited.hwaddr": "02:00:00:00:00:01"}}
	state := &api.InstanceState{StatusCode: api.Running, Network: map[string]api.InstanceStateNetwork{
		"enp0s1": {State: "up", Hwaddr: "02:00:00:00:00:01", Addresses: []api.InstanceStateNetworkAddress{
			{Family: "inet6", Address: "fd00::12", Netmask: "64", Scope: "global"},
			{Family: "inet", Address: "10.0.0.12", Netmask: "24", Scope: "global"},
			{Family: "inet", Address: "10.0.0.12", Netmask: "24", Scope: "global"},
		}},
		"eth3": {State: "down", Hwaddr: "02:00:00:00:00:03"},
	}}
	project := func(string) string { return "default" }
	result := projectNetwork(instance, state, project)
	if result.State != NetworkKnown || len(result.Attachments) != 2 {
		t.Fatalf("unexpected projection: %+v", result)
	}
	first := result.Attachments[0]
	if first.Project != "default" || first.Interface != "enp0s1" || first.Mapping != MappingResolved ||
		len(first.Addresses) != 2 || first.Addresses[0].Prefix.String() != "10.0.0.12/24" ||
		first.Addresses[1].Prefix.String() != "fd00::12/64" {
		t.Fatalf("unexpected attachment: %+v", first)
	}
	copy := result.DeepCopy()
	copy.Attachments[0].Addresses[0] = NetworkAddress{}
	if !result.Attachments[0].Addresses[0].Prefix.IsValid() {
		t.Fatal("address projection aliases its copy")
	}

	state.Network["eth3"] = state.Network["enp0s1"]
	result = projectNetwork(instance, state, project)
	if result.Attachments[0].Mapping != MappingAmbiguous || len(result.Attachments[0].Addresses) != 0 {
		t.Fatal("duplicate MAC yielded a selectable interface")
	}
	state.Network = nil
	if got := projectNetwork(instance, state, project); got.State != NetworkUnknown {
		t.Fatalf("missing runtime map: %+v", got)
	}
	instance.StatusCode = api.Stopped
	if got := projectNetwork(instance, nil, project); got.State != NetworkNotRunning {
		t.Fatalf("stopped instance: %+v", got)
	}
}

package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

type fixedIngressNetwork struct{ network *api.Network }

func (f fixedIngressNetwork) GetNetwork(context.Context, string) (*api.Network, string, error) {
	return f.network, "", nil
}

func TestIngressNetworkAdmission(t *testing.T) {
	g := &graph{nodes: map[resource.ID]node{
		"gateway": {config: &manifest.CompiledInstanceConfig{
			IngressNetworks: []manifest.IngressNetworkRequirement{{Name: "apps", CrossMember: true, DNSDomain: "incus"}},
		}},
	}}
	testCases := []struct {
		name, networkType, domain, want string
	}{
		{"OVN with default DNS", "ovn", "", ""},
		{"bridge across members", "bridge", "", "requires OVN"},
		{"different DNS domain", "ovn", "example.test", "does not provide DNS"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			reader := fixedIngressNetwork{&api.Network{
				Name: "apps", Type: tc.networkType, Managed: true, Status: api.NetworkStatusCreated,
				NetworkPut: api.NetworkPut{Config: map[string]string{"dns.domain": tc.domain}},
			}}
			source := sourceController{ingressNetworks: reader}
			err := source.verifyIngressNetworks(t.Context(), g)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}

package engine

import (
	"context"
	"fmt"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func (g *graph) ingressNetworkRequirements() map[manifest.IngressNetworkRequirement]struct{} {
	requirements := make(map[manifest.IngressNetworkRequirement]struct{})
	for _, n := range g.nodes {
		if n.config != nil {
			for _, requirement := range n.config.IngressNetworks {
				requirements[requirement] = struct{}{}
			}
		}
	}
	return requirements
}

func (s *sourceController) verifyIngressNetworks(ctx context.Context, g *graph) error {
	requirements := make([]manifest.IngressNetworkRequirement, 0)
	for requirement := range g.ingressNetworkRequirements() {
		requirements = append(requirements, requirement)
	}
	return verifyIngressRequirements(ctx, s.ingressNetworks, requirements)
}

func verifyIngressRequirements(ctx context.Context, reader ingressNetworkReader, requirements []manifest.IngressNetworkRequirement) error {
	observed := make(map[string]*api.Network)
	for _, requirement := range requirements {
		network := observed[requirement.Name]
		if network == nil {
			if reader == nil {
				return fmt.Errorf("cannot verify Ingress network %q", requirement.Name)
			}
			var err error
			network, _, err = reader.GetNetwork(ctx, requirement.Name)
			if err != nil || network == nil || network.Name != requirement.Name ||
				!network.Managed || network.Status != api.NetworkStatusCreated {
				return fmt.Errorf("ingress network %q is unavailable", requirement.Name)
			}
			observed[requirement.Name] = network
		}
		if requirement.CrossMember && network.Type != "ovn" {
			return fmt.Errorf("ingress network %q requires OVN for cross-member backends", requirement.Name)
		}
		if requirement.DNSDomain == "" {
			continue
		}
		domain := network.Config["dns.domain"]
		if domain == "" {
			domain = "incus"
		}
		if domain != requirement.DNSDomain || network.Config["dns.mode"] == "none" {
			return fmt.Errorf("ingress network %q does not provide DNS for %q", requirement.Name, requirement.DNSDomain)
		}
	}
	return nil
}

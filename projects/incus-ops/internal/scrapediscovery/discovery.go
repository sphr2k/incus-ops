// Package scrapediscovery renders portable Prometheus file-SD data.
package scrapediscovery

import (
	"cmp"
	"encoding/json"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
)

type targetGroup struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

// Render includes external targets independently of native coverage. The
// caller supplies only observations from the target project's complete scope.
func Render(targets []manifest.ScrapeTarget, instances map[observer.Key]observer.InstanceSpec) ([]byte, error) {
	ordered := slices.Clone(targets)
	slices.SortFunc(ordered, func(a, b manifest.ScrapeTarget) int {
		return cmp.Or(cmp.Compare(a.Metadata.Project, b.Metadata.Project), cmp.Compare(a.Metadata.Name, b.Metadata.Name))
	})
	groups := make([]targetGroup, 0, len(ordered))
	for _, target := range ordered {
		spec := target.Spec
		address, scheme, path := "", spec.Scheme, spec.Path
		if ref := spec.InstanceRef; ref != nil {
			key := observer.Key{Scope: observer.Scope{Project: target.Metadata.Project, Kind: observer.InstanceType}, Name: ref.Name}
			ip := resolve(instances[key], ref.Network)
			if !ip.IsValid() {
				continue
			}
			address = net.JoinHostPort(ip.String(), strconv.Itoa(spec.Port))
		} else {
			var err error
			address, scheme, path, err = spec.ExternalTarget()
			if err != nil {
				return nil, err
			}
		}

		labels := map[string]string{}
		maps.Copy(labels, spec.Labels)
		labels["job"] = target.Metadata.Name
		labels["instance"] = target.Metadata.Project + "/" + target.Metadata.Name
		labels["__scheme__"] = scheme
		labels["__metrics_path__"] = path
		labels["__scrape_interval__"] = spec.Interval
		labels["__scrape_timeout__"] = spec.Timeout
		groups = append(groups, targetGroup{Targets: []string{address}, Labels: labels})
	}
	return json.Marshal(groups)
}

func resolve(instance observer.InstanceSpec, name string) netip.Addr {
	if instance.Power != api.Running || instance.Network.State != observer.NetworkKnown {
		return netip.Addr{}
	}
	var selected *observer.NetworkAttachment
	for i := range instance.Network.Attachments {
		item := &instance.Network.Attachments[i]
		if item.Network != name {
			continue
		}
		if selected != nil {
			return netip.Addr{}
		}
		selected = item
	}
	if selected == nil || selected.Project == "" || selected.Mapping != observer.MappingResolved || selected.Link != "up" {
		return netip.Addr{}
	}
	var found netip.Addr
	for _, observed := range selected.Addresses {
		ip := observed.Prefix.Addr().Unmap()
		if observed.Scope != "global" || !ip.IsGlobalUnicast() {
			continue
		}
		if found.IsValid() && found != ip {
			return netip.Addr{}
		}
		found = ip
	}
	return found
}

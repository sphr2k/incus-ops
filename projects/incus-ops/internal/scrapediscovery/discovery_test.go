package scrapediscovery

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
)

func TestRenderStableIdentityAndFailClosedAddressSelection(t *testing.T) {
	target := manifest.ScrapeTarget{
		Metadata: manifest.Metadata{Project: "fixture", Name: "app"},
		Spec: manifest.ScrapeTargetSpec{
			InstanceRef: &manifest.ScrapeInstanceReference{Name: "workload", Network: "private"},
			Port:        9100, Scheme: "https", Path: "/custom", Interval: "20s", Timeout: "5s",
			Labels: map[string]string{"app": "fixture-app"},
		},
	}
	static := manifest.ScrapeTarget{
		Metadata: manifest.Metadata{Project: "fixture", Name: "external"},
		Spec: manifest.ScrapeTargetSpec{
			Endpoint: "https://metrics.example.invalid:9443/stats", Interval: "60s", Timeout: "10s",
		},
	}
	key := observer.Key{Scope: observer.Scope{Kind: observer.InstanceType, Project: "fixture"}, Name: "workload"}
	instance := observer.InstanceSpec{
		Power: api.Running,
		Network: observer.NetworkObservation{State: observer.NetworkKnown, Attachments: []observer.NetworkAttachment{{
			Project: "fixture", Network: "private", Interface: "eth0", Link: "up", Mapping: observer.MappingResolved,
			Addresses: []observer.NetworkAddress{
				{Prefix: netip.MustParsePrefix("fe80::1/64"), Scope: "link"},
				{Prefix: netip.MustParsePrefix("10.0.0.4/24"), Scope: "global"},
			},
		}}},
	}
	instances := map[observer.Key]observer.InstanceSpec{key: instance}
	render := func(targets ...manifest.ScrapeTarget) ([]byte, []targetGroup) {
		t.Helper()
		raw, err := Render(targets, instances)
		if err != nil {
			t.Fatal(err)
		}
		var groups []targetGroup
		if err := json.Unmarshal(raw, &groups); err != nil {
			t.Fatal(err)
		}
		return raw, groups
	}
	initial, groups := render(static, target)
	reversed, _ := render(target, static)
	if !bytes.Equal(initial, reversed) || len(groups) != 2 || groups[0].Targets[0] != "10.0.0.4:9100" ||
		groups[1].Targets[0] != "metrics.example.invalid:9443" {
		t.Fatalf("unexpected file-SD data %s", initial)
	}
	instance.Network.Attachments[0].Addresses[1].Prefix = netip.MustParsePrefix("fd00::4/64")
	_, moved := render(target, static)
	if moved[0].Targets[0] != "[fd00::4]:9100" ||
		moved[0].Labels["instance"] != groups[0].Labels["instance"] ||
		moved[0].Labels["job"] != groups[0].Labels["job"] ||
		moved[0].Labels["__scrape_interval__"] != "20s" || moved[0].Labels["__scrape_timeout__"] != "5s" ||
		moved[0].Labels["__metrics_path__"] != "/custom" || moved[0].Labels["__scheme__"] != "https" {
		t.Fatalf("unexpected moved target: %+v", moved[0])
	}
	instance.Network.Attachments[0].Addresses = append(instance.Network.Attachments[0].Addresses,
		observer.NetworkAddress{Prefix: netip.MustParsePrefix("10.0.0.5/24"), Scope: "global"})
	_, ambiguous := render(target, static)
	if len(ambiguous) != 1 || ambiguous[0].Labels["job"] != "external" {
		t.Fatalf("ambiguous address leaked into file-SD: %+v", ambiguous)
	}
	clear(instances)
	if empty, _ := render(target); string(empty) != "[]" {
		t.Fatalf("empty discovery must be a JSON array, got %s", empty)
	}
}

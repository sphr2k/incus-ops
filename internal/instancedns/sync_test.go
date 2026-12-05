package instancedns

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

type memoryRecords struct {
	records map[string]Record
	writes  int
}

func (m *memoryRecords) List(_ context.Context, name string) ([]Record, error) {
	if record, ok := m.records[name]; ok {
		return []Record{record}, nil
	}
	return nil, nil
}

func (m *memoryRecords) Create(_ context.Context, record Record) error {
	m.writes++
	record.ID = fmt.Sprint(m.writes)
	m.records[record.Name] = record
	return nil
}

func (m *memoryRecords) Update(_ context.Context, id string, record Record) error {
	m.writes++
	record.ID = id
	m.records[record.Name] = record
	return nil
}

func TestReconcileInstanceDNS(t *testing.T) {
	cfg := Config{Zone: "example.net", Target: "203.0.113.8", Owner: "homelab"}
	api := &memoryRecords{records: map[string]Record{}}
	set := manifest.Set{Instances: []manifest.Instance{
		testInstance("web", "web.example.net"),
		testInstance("grafana", "grafana.example.net"),
		testInstance("private", ""),
	}}
	if changes, err := Sync(t.Context(), cfg, set, api, false); err != nil || len(changes) != 2 || api.writes != 0 {
		t.Fatalf("plan did not stay read-only: changes=%v writes=%d error=%v", changes, api.writes, err)
	}
	for i := 0; i < 2; i++ {
		changes, err := Sync(t.Context(), cfg, set, api, true)
		if err != nil || len(changes) != 2 || api.writes != 2 {
			t.Fatalf("apply %d: changes=%v writes=%d error=%v", i, changes, api.writes, err)
		}
	}
	for _, record := range api.records {
		if record.Type != "A" || record.Content != cfg.Target || record.Proxied {
			t.Fatalf("wrong published record: %+v", record)
		}
	}
	web := api.records["web.example.net"]
	set.Instances[0].Spec.PublicDNS = nil
	cfg.Target = "edge.example.org"
	if _, err := Sync(t.Context(), cfg, set, api, true); err != nil ||
		api.records["web.example.net"] != web || api.records["grafana.example.net"].Content != cfg.Target ||
		api.records["grafana.example.net"].Type != "CNAME" {
		t.Fatalf("desired update or opt-out retention failed: %v", err)
	}
}

func TestConflictAndOutsideZonePreventAllWrites(t *testing.T) {
	cfg := Config{Zone: "example.net", Target: "203.0.113.8", Owner: "homelab"}
	foreign := Record{ID: "external", Name: "z.example.net", Type: "A", Content: "203.0.113.9"}
	api := &memoryRecords{records: map[string]Record{foreign.Name: foreign}}
	for _, host := range []string{"z.example.net", "z.notexample.net", "a.example.net"} {
		set := manifest.Set{Instances: []manifest.Instance{testInstance("first", "a.example.net"), testInstance("second", host)}}
		if _, err := Sync(t.Context(), cfg, set, api, true); err == nil || api.writes != 0 || api.records[foreign.Name] != foreign {
			t.Fatalf("invalid batch wrote records for %q: %v", host, err)
		}
	}
}

func TestManifestDNSValidation(t *testing.T) {
	const document = `apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata:
  name: web
spec:
  publicDNS:
    hostname: "%s"
  incus:
    type: container
`
	for _, name := range []string{"Web.example.net", "*.example.net", "web", "web.example.net."} {
		if _, err := manifest.Decode("test", strings.NewReader(fmt.Sprintf(document, name))); err == nil {
			t.Fatalf("accepted noncanonical name %q", name)
		}
	}
	if _, err := manifest.Decode("test", strings.NewReader(fmt.Sprintf(document, "web.example.net"))); err == nil {
		t.Fatal("accepted publication without a DNSProvider")
	}
}

func testInstance(name, host string) manifest.Instance {
	item := manifest.Instance{Metadata: manifest.Metadata{Name: name, Project: "homelab"}}
	if host != "" {
		item.Spec.PublicDNS = &manifest.PublicDNS{Hostname: host}
	}
	return item
}

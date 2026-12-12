package instancedns

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

type memoryRecords struct {
	records  map[string]Record
	siblings []Record
	writes   int
}

func (m *memoryRecords) List(_ context.Context, name string) ([]Record, error) {
	var records []Record
	if record, ok := m.records[name]; ok {
		records = append(records, record)
	}
	for _, record := range m.siblings {
		if record.Name == name {
			records = append(records, record)
		}
	}
	return records, nil
}

func (m *memoryRecords) Owned(_ context.Context, comment string) ([]Record, error) {
	var records []Record
	for _, record := range m.records {
		if strings.EqualFold(record.Comment, comment) {
			records = append(records, record)
		}
	}
	for _, record := range m.siblings {
		if strings.EqualFold(record.Comment, comment) {
			records = append(records, record)
		}
	}
	return records, nil
}

func (m *memoryRecords) Delete(_ context.Context, id string) error {
	m.writes++
	for name, record := range m.records {
		if record.ID == id {
			delete(m.records, name)
		}
	}
	return nil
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
	cfg := Config{Zone: "example.net", Target: "203.0.113.8", Owner: "homelab", AllowedDomains: []string{"example.net"}}
	api := &memoryRecords{records: map[string]Record{}}
	publications := []Publication{
		testInstance("web", "web.example.net"),
		testInstance("grafana", "grafana.example.net"),
	}
	if changes, err := Sync(t.Context(), cfg, publications, api, false); err != nil || len(changes) != 2 || api.writes != 0 {
		t.Fatalf("plan did not stay read-only: changes=%v writes=%d error=%v", changes, api.writes, err)
	}
	for i := 0; i < 2; i++ {
		changes, err := Sync(t.Context(), cfg, publications, api, true)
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
	publications = publications[1:]
	cfg.Target = "edge.example.org"
	if _, err := Sync(t.Context(), cfg, publications, api, true); err != nil ||
		api.records["web.example.net"] != web || api.records["grafana.example.net"].Content != cfg.Target ||
		api.records["grafana.example.net"].Type != "CNAME" {
		t.Fatalf("desired update or opt-out retention failed: %v", err)
	}
}

func TestConflictAndOutsideZonePreventAllWrites(t *testing.T) {
	cfg := Config{Zone: "example.net", Target: "203.0.113.8", Owner: "homelab", AllowedDomains: []string{"example.net"}}
	foreign := Record{ID: "external", Name: "z.example.net", Type: "A", Content: "203.0.113.9"}
	api := &memoryRecords{records: map[string]Record{foreign.Name: foreign}}
	for _, host := range []string{"z.example.net", "z.notexample.net", "a.example.net"} {
		publications := []Publication{testInstance("first", "a.example.net"), testInstance("second", host)}
		if _, err := Sync(t.Context(), cfg, publications, api, true); err == nil || api.writes != 0 || api.records[foreign.Name] != foreign {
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
  dns:
    - hostname: "%s"
      providerRef:
        name: "unresolved"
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

func testInstance(name, host string) Publication {
	return Publication{Instance: name, Hostname: host, Project: "homelab"}
}

func TestDNSAddressFamiliesCanCoexist(t *testing.T) {
	cfg := Config{Zone: "example.net", Target: "203.0.113.8", Owner: "homelab", AllowedDomains: []string{"example.net"}}
	host := "web.example.net"
	sibling := Record{ID: "existing", Name: host, Type: "AAAA", Content: "2001:db8::8"}
	api := &memoryRecords{records: map[string]Record{}, siblings: []Record{sibling}}
	publications := []Publication{testInstance("web", host)}
	for range 2 {
		if _, err := Sync(t.Context(), cfg, publications, api, true); err != nil || api.writes != 1 {
			t.Fatalf("dual-stack reconcile: writes=%d error=%v", api.writes, err)
		}
	}
	cfg.Target = "alias.example.org"
	if _, err := Sync(t.Context(), cfg, publications, api, true); err == nil || api.writes != 1 {
		t.Fatalf("unsafe CNAME replacement: writes=%d error=%v", api.writes, err)
	}
}

func TestReconcileInstanceDNSHandoffAcrossInstances(t *testing.T) {
	cfg := Config{Zone: "example.net", Target: "edge.example.net", Owner: "homelab", AllowedDomains: []string{"example.net"}}
	api := &memoryRecords{records: map[string]Record{}}
	if _, err := Sync(t.Context(), cfg, []Publication{testInstance("ingress-old", "app.example.net")}, api, true); err != nil {
		t.Fatalf("initial publish failed: %v", err)
	}
	if got, want := api.records["app.example.net"].Comment, ownerComment("homelab", "homelab"); got != want {
		t.Fatalf("record comment = %q; want %q", got, want)
	}
	changes, err := Sync(t.Context(), cfg, []Publication{testInstance("ingress-new", "app.example.net")}, api, true)
	if err != nil {
		t.Fatalf("handoff across instances in same owner/project failed: %v", err)
	}
	if len(changes) != 1 || changes[0].Action != "unchanged" || api.writes != 1 {
		t.Fatalf("unexpected handoff changes=%+v writes=%d", changes, api.writes)
	}
	otherOwner := Config{Zone: "example.net", Target: "edge.example.net", Owner: "other", AllowedDomains: []string{"example.net"}}
	if _, err := Sync(t.Context(), otherOwner, []Publication{testInstance("ingress-new", "app.example.net")}, api, true); err == nil {
		t.Fatal("expected conflict for different DNS owner")
	}
}

func TestReconcileInstanceDNSMigratesLegacyInstanceComment(t *testing.T) {
	cfg := Config{Zone: "example.net", Target: "edge.example.net", Owner: "homelab", AllowedDomains: []string{"example.net"}}
	legacy := Record{
		ID:      "legacy-1",
		Type:    "CNAME",
		Name:    "app.example.net",
		Content: "edge.example.net",
		TTL:     1,
		Comment: legacyInstanceComment("homelab", "homelab", "web"),
	}
	api := &memoryRecords{records: map[string]Record{"app.example.net": legacy}}
	changes, err := Sync(t.Context(), cfg, []Publication{testInstance("web", "app.example.net")}, api, true)
	if err != nil {
		t.Fatalf("legacy comment migration failed: %v", err)
	}
	if len(changes) != 1 || changes[0].Action != "update" || api.writes != 1 {
		t.Fatalf("expected in-place update for legacy comment, got changes=%+v writes=%d", changes, api.writes)
	}
	if got, want := api.records["app.example.net"].Comment, ownerComment("homelab", "homelab"); got != want {
		t.Fatalf("migrated comment = %q; want %q", got, want)
	}
	changes, err = Sync(t.Context(), cfg, []Publication{testInstance("web", "app.example.net")}, api, true)
	if err != nil || len(changes) != 1 || changes[0].Action != "unchanged" || api.writes != 1 {
		t.Fatalf("legacy migration was not stable: changes=%+v writes=%d error=%v", changes, api.writes, err)
	}
}

func TestReconcileInstanceDNSRejectsForeignLegacyComment(t *testing.T) {
	cfg := Config{Zone: "example.net", Target: "edge.example.net", Owner: "homelab", AllowedDomains: []string{"example.net"}}
	legacy := Record{
		ID:      "legacy-other",
		Type:    "CNAME",
		Name:    "app.example.net",
		Content: "edge.example.net",
		TTL:     1,
		Comment: legacyInstanceComment("homelab", "homelab", "ingress-old"),
	}
	api := &memoryRecords{records: map[string]Record{"app.example.net": legacy}}
	if _, err := Sync(t.Context(), cfg, []Publication{testInstance("ingress-new", "app.example.net")}, api, true); err == nil || api.writes != 0 {
		t.Fatalf("foreign instance legacy comment was adopted: writes=%d error=%v", api.writes, err)
	}
	if api.records["app.example.net"] != legacy {
		t.Fatal("rejected legacy record was modified")
	}
}

func TestStaleOwnedRecordsAreRemovedAndForeignOnesStay(t *testing.T) {
	cfg := Config{Zone: "example.net", Target: "203.0.113.8", Owner: "homelab", AllowedDomains: []string{"example.net"}, Projects: []string{"homelab"}}
	api := &memoryRecords{records: map[string]Record{}}
	publications := []Publication{
		testInstance("web", "web.example.net"),
		testInstance("mail", "mail.example.net"),
	}
	if _, err := Sync(t.Context(), cfg, publications, api, true); err != nil || len(api.records) != 2 {
		t.Fatalf("publish: %v %v", api.records, err)
	}
	// Foreign records: another owner, another project, no comment.
	api.records["other.example.net"] = Record{ID: "f1", Type: "A", Name: "other.example.net", Content: "192.0.2.9", TTL: 1, Comment: ownerComment("someone", "homelab")}
	api.records["elsewhere.example.net"] = Record{ID: "f2", Type: "A", Name: "elsewhere.example.net", Content: "192.0.2.9", TTL: 1, Comment: ownerComment("homelab", "other")}
	api.records["plain.example.net"] = Record{ID: "f3", Type: "A", Name: "plain.example.net", Content: "192.0.2.9", TTL: 1}

	// mail is no longer published.
	publications = publications[:1]
	changes, err := Sync(t.Context(), cfg, publications, api, false)
	if err != nil || len(changes) != 2 || changes[1] != (Change{Action: "delete", Name: "mail.example.net"}) {
		t.Fatalf("plan: %v %v", changes, err)
	}
	if _, ok := api.records["mail.example.net"]; !ok {
		t.Fatal("planning removed a record")
	}
	if _, err := Sync(t.Context(), cfg, publications, api, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := api.records["mail.example.net"]; ok {
		t.Fatal("the unpublished owned record stayed")
	}
	for _, name := range []string{"web.example.net", "other.example.net", "elsewhere.example.net", "plain.example.net"} {
		if _, ok := api.records[name]; !ok {
			t.Fatalf("%s was removed", name)
		}
	}
	// Nothing published any more: every owned record of the project goes.
	if _, err := Sync(t.Context(), cfg, nil, api, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := api.records["web.example.net"]; ok || len(api.records) != 3 {
		t.Fatalf("records after the last publication left: %v", api.records)
	}
}

func TestRecordsOfAnotherProviderWithTheSameOwnerStay(t *testing.T) {
	cfg := Config{Zone: "example.net", Target: "203.0.113.8", Owner: "homelab", AllowedDomains: []string{"example.net"}, Projects: []string{"homelab"}}
	api := &memoryRecords{records: map[string]Record{}}
	if _, err := Sync(t.Context(), cfg, []Publication{testInstance("web", "web.example.net"), testInstance("mail", "mail.example.net")}, api, true); err != nil {
		t.Fatal(err)
	}
	// mail.example.net moved to another provider with the same owner.
	cfg.Published = []string{"mail.example.net"}
	changes, err := Sync(t.Context(), cfg, []Publication{testInstance("web", "web.example.net")}, api, true)
	if err != nil || len(changes) != 1 {
		t.Fatalf("changes %v, %v", changes, err)
	}
	if _, ok := api.records["mail.example.net"]; !ok {
		t.Fatal("a hostname published by another provider was removed")
	}
}

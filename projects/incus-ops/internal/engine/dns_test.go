//go:build linux || darwin

package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/instancedns"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type dnsTestZone struct {
	record *instancedns.Record
	writes int
}

func (*dnsTestZone) CheckZone(context.Context, string) error { return nil }
func (z *dnsTestZone) List(context.Context, string) ([]instancedns.Record, error) {
	if z.record == nil {
		return nil, nil
	}
	return []instancedns.Record{*z.record}, nil
}
func (z *dnsTestZone) Owned(_ context.Context, comment string) ([]instancedns.Record, error) {
	if z.record == nil || z.record.Comment != comment {
		return nil, nil
	}
	return []instancedns.Record{*z.record}, nil
}
func (z *dnsTestZone) Delete(_ context.Context, id string) error {
	z.writes++
	if z.record != nil && z.record.ID == id {
		z.record = nil
	}
	return nil
}
func (z *dnsTestZone) Create(_ context.Context, record instancedns.Record) error {
	z.writes++
	record.ID = "test-record"
	z.record = &record
	return nil
}
func (z *dnsTestZone) Update(_ context.Context, id string, record instancedns.Record) error {
	z.writes++
	record.ID = id
	z.record = &record
	return nil
}

func TestDNSControllerWaitsForRevisionAndCredential(t *testing.T) {
	ctx := t.Context()
	epoch, session := uuid.New(), uuid.New()
	controlDir := testControlDir(t)
	hub := brokercontrol.NewStatusHub(session)
	client := startTestBrokerControl(t, controlDir, testBrokerControl{hub: hub})
	store := newPolicyJournal(t)
	revision, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	zoneID := strings.Repeat("a", 32)
	plan := dnsPlan{
		config: manifest.DNSProviderSpec{Type: "cloudflare", AllowedDomains: []string{"example.net"},
			Cloudflare: &manifest.CloudflareDNSSpec{ZoneID: zoneID, Zone: "example.net", Target: "192.0.2.1", Owner: "fixture"}},
		publications: []instancedns.Publication{{Hostname: "web.example.net", Project: "example", Instance: "web"}},
		projects:     []string{"example"},
	}
	// The reconciler resolves the token itself, from its own credentials.
	credentials := t.TempDir()
	tokenDir := filepath.Join(credentials, "ops-credentials", "dns")
	if err := os.MkdirAll(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	authority, err := material.NewAuthority(material.Config{CredentialsDir: credentials})
	if err != nil {
		t.Fatal(err)
	}
	grant := policy.DNSGrant{ZoneID: zoneID, Token: policy.Projection{Key: "token",
		Source: policy.ProviderSource{LocalFile: &policy.LocalSource{Volume: "ops-credentials", Directory: "dns"}}}}
	snapshot := sourceSpec{Revision: revision, Fresh: true, graph: &graph{
		dnsPlans: map[string]dnsPlan{"public": plan}, dns: map[string]policy.DNSGrant{"public": grant}}}
	cache := state.WrapCore(inmem.NewState())
	if err := cache.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), snapshot)); err != nil {
		t.Fatal(err)
	}
	prepared, err := store.PreparePolicy(ctx, revision, epoch, nil)
	if err != nil {
		t.Fatal(err)
	}
	zone := new(dnsTestZone)
	controller := dnsController{store: store, st: cache, rpc: client, epoch: epoch, authority: authority,
		newProvider: func(id, name, token string) dnsProviderClient {
			if id != zoneID || name != "example.net" || token != "fixture-token" {
				t.Error("provider received invalid scope or token")
			}
			return zone
		}}
	check := func(want string, writes int) {
		t.Helper()
		if got := controller.sync(ctx)["public"].Reason; got != want || zone.writes != writes {
			t.Fatalf("reason %q with %d writes, want %q with %d", got, zone.writes, want, writes)
		}
	}
	check("dns_waiting_for_broker", 0)
	writeACK := func(at time.Time) {
		t.Helper()

		ack := policy.Ack{Version: policy.Version, Revision: prepared.Revision, Ready: []string{}, RefreshedAt: at}
		hub.Publish(session, prepared.Revision, ack, policy.RefreshReport{}, nil, at)
	}
	writeACK(time.Now().Add(-time.Minute))
	check("dns_waiting_for_broker", 0)
	writeACK(time.Now())
	check("dns_credential_unavailable", 0)

	// The token appears in the reconciler's credentials; no broker is asked.
	if err := os.WriteFile(filepath.Join(tokenDir, "token"), []byte("fixture-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("dns_ready", 1)
	check("dns_ready", 1)

	// The hostname is no longer published: the owned record goes.
	plan.publications = nil
	snapshot.graph.dnsPlans["public"] = plan
	current, err := cache.Get(ctx, metadata(sourceType, sourceID))
	if err != nil {
		t.Fatal(err)
	}
	updated := current.DeepCopy().(*typed.Resource[sourceSpec, sourceExtension])
	*updated.TypedSpec() = snapshot
	if err := cache.Update(ctx, updated); err != nil {
		t.Fatal(err)
	}
	check("dns_idle", 2)
	if zone.record != nil {
		t.Fatalf("the unpublished record stayed: %+v", zone.record)
	}
	check("dns_idle", 2)
}

func TestACMEOnlyProviderStaysOutOfRecordReconciliation(t *testing.T) {
	acme := dnsPlan{config: manifest.DNSProviderSpec{Type: "cloudflare", AllowedDomains: []string{"example.net"},
		Cloudflare: &manifest.CloudflareDNSSpec{ZoneID: strings.Repeat("a", 32), Zone: "example.net"}}}
	if acme.publishes() {
		t.Fatal("an ACME-only provider reconciles address records")
	}
	publishing := acme
	publishing.config.Cloudflare = &manifest.CloudflareDNSSpec{ZoneID: strings.Repeat("a", 32), Zone: "example.net", Target: "192.0.2.1", Owner: "fixture"}
	if !publishing.publishes() {
		t.Fatal("a publishing provider without publications does not clean up")
	}
}

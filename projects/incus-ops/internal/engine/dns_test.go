//go:build linux || darwin

package engine

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/instancedns"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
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
	cfg := BrokerPolicyConfig{PolicyDir: t.TempDir(), Epoch: uuid.New()}
	ackDir, err := os.MkdirTemp("/tmp", "dns-test.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(ackDir) })
	cfg.AckDir = ackDir
	volumes, err := openPolicyVolumes(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = volumes.close() }()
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
	}
	snapshot := sourceSpec{Revision: revision, Fresh: true, graph: &graph{dnsPlans: map[string]dnsPlan{"public": plan}}}
	cache := state.WrapCore(inmem.NewState())
	if err := cache.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), snapshot)); err != nil {
		t.Fatal(err)
	}
	prepared, err := store.PreparePolicy(ctx, revision, cfg.Epoch, nil)
	if err != nil {
		t.Fatal(err)
	}
	zone := new(dnsTestZone)
	controller := dnsController{store: store, st: cache, volumes: volumes, epoch: cfg.Epoch,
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
		raw, err := json.Marshal(policy.Ack{Version: policy.Version, Revision: prepared.Revision, Ready: []string{}, RefreshedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		if err := policy.WriteFile(volumes.incoming, policy.AckFile, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeACK(time.Now().Add(-time.Minute))
	check("dns_waiting_for_broker", 0)
	writeACK(time.Now())
	check("dns_credential_unavailable", 0)

	listener, err := net.Listen("unix", filepath.Join(ackDir, policy.DNSCredentialSocket))
	if err != nil {
		t.Fatal(err)
	}
	var available atomic.Bool
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req policy.DNSCredentialRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Revision != prepared.Revision ||
			req.Provider != "public" || req.ZoneID != zoneID {
			t.Error("unexpected broker request")
		}
		if !available.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("fixture-token"))
	})}
	defer func() { _ = server.Close() }()
	go func() { _ = server.Serve(listener) }()
	check("dns_credential_unavailable", 0)
	available.Store(true)
	check("dns_ready", 1)
	check("dns_ready", 1)
}

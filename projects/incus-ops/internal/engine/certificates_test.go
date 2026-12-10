package engine

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/libdns/libdns"

	"github.com/sphr2k/incus-ops/internal/certs"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

type noopDNSProvider struct{}

func (noopDNSProvider) AppendRecords(context.Context, string, []libdns.Record) ([]libdns.Record, error) {
	return nil, nil
}
func (noopDNSProvider) DeleteRecords(context.Context, string, []libdns.Record) ([]libdns.Record, error) {
	return nil, nil
}

type stubCertManager struct {
	mu       sync.Mutex
	ensureFn func(ctx context.Context, req certs.EnsureRequest) (certs.EnsureResult, error)
	revokeFn func(name string) error
	revoked  []string
}

func (s *stubCertManager) Ensure(ctx context.Context, req certs.EnsureRequest) (certs.EnsureResult, error) {
	return s.ensureFn(ctx, req)
}

func (s *stubCertManager) Held(context.Context) ([]string, error) { return nil, nil }

func (s *stubCertManager) Revoke(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revoked = append(s.revoked, name)
	if s.revokeFn != nil {
		return s.revokeFn(name)
	}
	return nil
}

func TestCertificateControllerParallelProgressAndFencing(t *testing.T) {
	ctx := t.Context()
	st := state.WrapCore(inmem.NewState())
	metrics := telemetry.NewReconcile()
	rev := journal.Revision{Commit: strings.Repeat("a", 40), Generation: 1}

	stalledStarted := make(chan struct{})
	releaseStalled := make(chan struct{})
	var fastDone atomic.Bool

	mgr := &stubCertManager{
		ensureFn: func(ctx context.Context, req certs.EnsureRequest) (certs.EnsureResult, error) {
			if req.Name == "cert-slow" {
				close(stalledStarted)
				select {
				case <-releaseStalled:
				case <-ctx.Done():
					return certs.EnsureResult{}, ctx.Err()
				}
			}
			if req.Name == "cert-fast" {
				fastDone.Store(true)
			}
			return certs.EnsureResult{
				Generation: "gen-" + req.Name,
				NotAfter:   time.Now().Add(30 * 24 * time.Hour),
				SANs:       req.DNSNames,
				Changed:    true,
			}, nil
		},
	}

	ctrl := &certificateController{
		st:      st,
		manager: mgr,
		metrics: metrics,
		newProvider: func(string, manifest.DNSProviderSpec, policy.Revision) certmagic.DNSProvider {
			return noopDNSProvider{}
		},
	}

	g := &graph{
		dnsPlans: map[string]dnsPlan{
			"cf": {config: manifest.DNSProviderSpec{
				Type:           "cloudflare",
				AllowedDomains: []string{"apps.example.test"},
				Cloudflare:     &manifest.CloudflareDNSSpec{ZoneID: strings.Repeat("a", 32), Zone: "example.test"},
			}},
		},
		certificates: map[string]manifest.Certificate{
			"cert-slow": {Metadata: manifest.Metadata{Name: "cert-slow", Project: "prod"}, Spec: manifest.CertificateSpec{DNSNames: []string{"*.apps.example.test"}, DNSProviderRef: manifest.NamedReference{Name: "cf"}}},
			"cert-fast": {Metadata: manifest.Metadata{Name: "cert-fast", Project: "prod"}, Spec: manifest.CertificateSpec{DNSNames: []string{"api.apps.example.test"}, DNSProviderRef: manifest.NamedReference{Name: "cf"}}},
		},
	}

	// 1. Unverified source must fence issuance.
	staleStatus := ctrl.reconcileOne(ctx, sourceSpec{Revision: rev, Fresh: false, graph: g}, g.certificates["cert-fast"], policy.Revision{}, true)
	if staleStatus.Ready || staleStatus.Reason != "source_unverified" {
		t.Fatalf("stale source was not fenced: %+v", staleStatus)
	}

	// 2. Parallel independent progress: cert-fast completes while cert-slow is stalled.
	active := sourceSpec{Revision: rev, Fresh: true, graph: g}
	if err := st.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), active)); err != nil {
		t.Fatal(err)
	}

	// Run two goroutines simulating syncAll's bounded parallel worker dispatch.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = ctrl.reconcileOne(ctx, active, g.certificates["cert-slow"], policy.Revision{}, true)
	}()
	<-stalledStarted
	var fastRes CertificateStatus
	go func() {
		defer wg.Done()
		fastRes = ctrl.reconcileOne(ctx, active, g.certificates["cert-fast"], policy.Revision{}, true)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for !fastDone.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !fastDone.Load() {
		t.Fatal("cert-fast was blocked by stalled cert-slow")
	}
	close(releaseStalled)
	wg.Wait()
	if !fastRes.Ready || fastRes.Generation != "gen-cert-fast" {
		t.Fatalf("unexpected fast cert status: %+v", fastRes)
	}
}

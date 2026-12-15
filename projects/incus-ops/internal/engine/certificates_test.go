package engine

import (
	"context"
	"strings"
	"sync"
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

func TestCertificateControllerPublishesWhileAnotherCertificateIsStalled(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	st := state.WrapCore(inmem.NewState())
	metrics := telemetry.NewReconcile()
	rev := journal.Revision{Commit: strings.Repeat("a", 40), Generation: 1}

	stalledStarted := make(chan struct{})
	releaseStalled := make(chan struct{})
	var signalStalled sync.Once

	mgr := &stubCertManager{
		ensureFn: func(ctx context.Context, req certs.EnsureRequest) (certs.EnsureResult, error) {
			if req.Name == "cert-slow" {
				signalStalled.Do(func() { close(stalledStarted) })
				select {
				case <-releaseStalled:
				case <-ctx.Done():
					return certs.EnsureResult{}, ctx.Err()
				}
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

	declared := typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID),
		sourceSpec{Revision: rev, graph: g})
	if err := st.Create(ctx, declared); err != nil {
		t.Fatal(err)
	}
	startLoop(t, ctx, cancel, st, ctrl)
	status := func(name string) CertificateStatus {
		item, err := st.Get(ctx, metadata(certStatusType, name))
		if err != nil {
			return CertificateStatus{}
		}
		return *item.(*certStatusResource).TypedSpec()
	}
	eventuallyTrue(t, ctx, "unverified source to block issuance", func() bool {
		result := status("cert-fast")
		return !result.Ready && result.Reason == "source_unverified"
	})
	select {
	case <-stalledStarted:
		t.Fatal("unverified source reached the certificate manager")
	default:
	}
	current, err := st.Get(ctx, declared.Metadata())
	if err != nil {
		t.Fatal(err)
	}
	source := current.(*sourceResource)
	source.TypedSpec().Fresh = true
	if err := st.Update(ctx, source); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stalledStarted:
	case <-ctx.Done():
		t.Fatal("slow certificate never reached the certificate manager")
	}
	eventuallyTrue(t, ctx, "fast certificate status while slow issuance is blocked", func() bool {
		result := status("cert-fast")
		return result.Ready && result.Generation == "gen-cert-fast"
	})
	if result := status("cert-slow"); result.Ready {
		t.Fatalf("blocked certificate unexpectedly ready: %+v", result)
	}
	close(releaseStalled)
	eventuallyTrue(t, ctx, "slow certificate status after release", func() bool {
		result := status("cert-slow")
		return result.Ready && result.Generation == "gen-cert-slow"
	})
}

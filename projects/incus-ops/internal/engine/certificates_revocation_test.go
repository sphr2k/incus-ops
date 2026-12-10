package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/certs"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

// A Certificate removed from Git keeps its status, as retry evidence, until
// its material has actually been revoked.
func TestRemovedCertificateKeepsStatusUntilRevocationSucceeds(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	st := state.WrapCore(inmem.NewState())

	var revokeFails atomic.Bool
	revokeFails.Store(true)
	mgr := &stubCertManager{
		ensureFn: func(_ context.Context, req certs.EnsureRequest) (certs.EnsureResult, error) {
			return certs.EnsureResult{Generation: "gen-" + req.Name, NotAfter: time.Now().Add(24 * time.Hour), SANs: req.DNSNames}, nil
		},
		revokeFn: func(string) error {
			if revokeFails.Load() {
				return errors.New("storage unavailable")
			}
			return nil
		},
	}
	loop, err := cosi.NewRuntime(st, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if err := loop.RegisterController(&certificateController{
		st: st, manager: mgr, metrics: telemetry.NewReconcile(),
		newProvider: func(string, manifest.DNSProviderSpec, policy.Revision) certmagic.DNSProvider {
			return noopDNSProvider{}
		},
	}); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- loop.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-finished; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()

	certificate := func(name string) manifest.Certificate {
		return manifest.Certificate{Metadata: manifest.Metadata{Name: name, Project: "prod"},
			Spec: manifest.CertificateSpec{DNSNames: []string{name + ".apps.example.test"}, DNSProviderRef: manifest.NamedReference{Name: "cf"}}}
	}
	source := func(generation uint64, names ...string) sourceSpec {
		g := &graph{
			dnsPlans: map[string]dnsPlan{"cf": {config: manifest.DNSProviderSpec{
				Type: "cloudflare", AllowedDomains: []string{"apps.example.test"},
				Cloudflare: &manifest.CloudflareDNSSpec{ZoneID: strings.Repeat("a", 32), Zone: "example.test"},
			}}},
			certificates: map[string]manifest.Certificate{},
		}
		for _, name := range names {
			g.certificates[name] = certificate(name)
		}
		return sourceSpec{Revision: journal.Revision{Commit: strings.Repeat("a", 40), Generation: generation}, Fresh: true, graph: g}
	}
	publish := func(spec sourceSpec) {
		t.Helper()
		res := typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), spec)
		if spec.Revision.Generation == 1 {
			if err := st.Create(ctx, res); err != nil {
				t.Fatal(err)
			}
			return
		}
		if _, err := st.UpdateWithConflicts(ctx, res.Metadata(), func(r resource.Resource) error {
			*r.(*sourceResource).TypedSpec() = spec
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// status reports the certificate status, or ok=false once it is gone.
	status := func(name string) (CertificateStatus, bool) {
		t.Helper()
		res, err := st.Get(ctx, metadata(certStatusType, name))
		if state.IsNotFoundError(err) {
			return CertificateStatus{}, false
		}
		if err != nil {
			t.Fatal(err)
		}
		return *res.(*certStatusResource).TypedSpec(), true
	}
	eventually := func(what string, condition func() bool) {
		t.Helper()
		for !condition() {
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	publish(source(1, "keep", "gone"))
	eventually("both certificates ready", func() bool {
		keep, _ := status("keep")
		gone, _ := status("gone")
		return keep.Ready && gone.Ready
	})

	publish(source(2, "keep"))
	eventually("failed revocation to be reported", func() bool {
		gone, ok := status("gone")
		return ok && !gone.Ready && gone.Reason == certRevocationFailed && gone.Generation == ""
	})
	if keep, ok := status("keep"); !ok || !keep.Ready {
		t.Fatalf("a failed revocation blocked an unrelated certificate: %+v", keep)
	}

	revokeFails.Store(false)
	publish(source(3, "keep"))
	eventually("status removal after successful revocation", func() bool {
		_, ok := status("gone")
		return !ok
	})
}

// After a restart there is no status left. Material that is still held for an
// undeclared Certificate is revoked anyway, and a failure is reported and
// retried, through the real manager and its storage.
func TestRestartStillRevokesHeldMaterialOfRemovedCertificate(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not fail deletion for root")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	storageDir, exportDir := filepath.Join(t.TempDir(), "storage"), filepath.Join(t.TempDir(), "export")
	mgr, err := certs.NewManager(certs.Config{StorageDir: storageDir, ExportDir: exportDir, ACMEEmail: "ops@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	// Material left behind by a previous reconciler process.
	private, exported := filepath.Join(storageDir, "incus-ops-certs", "gone"), filepath.Join(exportDir, "gone")
	for _, dir := range []string{private, exported} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "key.pem"), []byte("synthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Deleting from a read-only parent fails until it is writable again.
	lock := func(mode os.FileMode) {
		t.Helper()
		if err := os.Chmod(filepath.Dir(private), mode); err != nil {
			t.Fatal(err)
		}
	}
	lock(0o500)
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(private), 0o700) })

	st := state.WrapCore(inmem.NewState())
	loop, err := cosi.NewRuntime(st, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if err := loop.RegisterController(&certificateController{st: st, manager: mgr, metrics: telemetry.NewReconcile()}); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- loop.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-finished; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	source := func(generation uint64) *sourceResource {
		return typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), sourceSpec{
			Revision: journal.Revision{Commit: strings.Repeat("a", 40), Generation: generation}, Fresh: true,
			graph: &graph{certificates: map[string]manifest.Certificate{}},
		})
	}
	eventually := func(what string, condition func() bool) {
		t.Helper()
		for !condition() {
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}

	if err := st.Create(ctx, source(1)); err != nil {
		t.Fatal(err)
	}
	eventually("failed revocation to be reported", func() bool {
		res, err := st.Get(ctx, metadata(certStatusType, "gone"))
		return err == nil && res.(*certStatusResource).TypedSpec().Reason == certRevocationFailed
	})
	if exists(exported) {
		t.Fatal("exported material is still served after a failed revocation")
	}
	if !exists(private) {
		t.Fatal("fixture did not keep the private material whose deletion failed")
	}

	lock(0o700)
	if _, err := st.UpdateWithConflicts(ctx, source(1).Metadata(), func(r resource.Resource) error {
		*r.(*sourceResource).TypedSpec() = *source(2).TypedSpec()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	eventually("private material and status removal", func() bool {
		_, err := st.Get(ctx, metadata(certStatusType, "gone"))
		return state.IsNotFoundError(err) && !exists(private)
	})
}

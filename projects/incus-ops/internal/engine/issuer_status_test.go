package engine

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/cosi-project/runtime/pkg/controller"
	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/certs"
	"github.com/sphr2k/incus-ops/internal/issuer"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

// The internal issuer serves the same seams as the ACME manager: the
// certificate controller's manager and material's certificate reader.
var (
	_ certificateManager         = (*issuer.Issuer)(nil)
	_ material.CertificateReader = (*issuer.Issuer)(nil)
)

func startLoop(t *testing.T, ctx context.Context, cancel context.CancelFunc, st state.State, controllers ...controller.Controller) {
	t.Helper()
	loop, err := cosi.NewRuntime(st, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	for _, ctrl := range controllers {
		if err := loop.RegisterController(ctrl); err != nil {
			t.Fatal(err)
		}
	}
	finished := make(chan error, 1)
	go func() { finished <- loop.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-finished; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
}

func eventuallyTrue(t *testing.T, ctx context.Context, what string, cond func() bool) {
	t.Helper()
	for !cond() {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", what)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// The issuer's COSI status carries CA and certificate metadata, and no byte
// of any private key, PEM or DER, in any encoding. A resync that finds the
// same content leaves the resources untouched.
func TestIssuerStatusPublishesMetadataWithoutKeyMaterial(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	iss, err := issuer.Open(issuer.Config{Dir: t.TempDir(), Name: "status-test"})
	if err != nil {
		t.Fatal(err)
	}
	req := certs.EnsureRequest{
		Name:        "svc",
		DNSNames:    []string{"svc.internal.test"},
		IPAddresses: []net.IP{net.IPv4(192, 0, 2, 7)},
		URIs:        []*url.URL{{Scheme: "spiffe", Host: "internal.test", Path: "/svc"}},
	}
	issued, err := iss.Ensure(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	proj, err := iss.ReadProjection(ctx, req.Name)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(proj.ChainPEM, proj.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}

	st := state.WrapCore(inmem.NewState())
	startLoop(t, ctx, cancel, st, &issuerStatusController{issuers: []issuerMetadata{iss}, period: 10 * time.Millisecond})

	var caRes, certRes resource.Resource
	eventuallyTrue(t, ctx, "issuer status", func() bool {
		var caErr, certErr error
		caRes, caErr = st.Get(ctx, metadata(issuerStatusType, string(issuer.PurposeGeneral)))
		certRes, certErr = st.Get(ctx, metadata(issuedCertStatusType, "general/svc"))
		return caErr == nil && certErr == nil
	})
	caStatus := *caRes.(*issuerStatusResource).TypedSpec()
	certStatus := *certRes.(*issuedCertStatusResource).TypedSpec()

	if want := iss.CA(); caStatus.Fingerprint != want.Fingerprint || caStatus.Generation != want.Generation ||
		!caStatus.NotAfter.Equal(want.NotAfter) || caStatus.Purpose != "general" || caStatus.ObservedAt.IsZero() {
		t.Fatalf("issuer status = %+v, want %+v", caStatus, want)
	}
	if certStatus.Generation != issued.Generation || !certStatus.NotAfter.Equal(issued.NotAfter) || certStatus.CommonName != req.Name ||
		!slices.Equal(certStatus.DNSNames, req.DNSNames) || !slices.Equal(certStatus.IPAddresses, []string{"192.0.2.7"}) ||
		!slices.Equal(certStatus.URIs, []string{req.URIs[0].String()}) {
		t.Fatalf("issued certificate status = %+v", certStatus)
	}

	for _, spec := range []any{caStatus, certStatus} {
		assertNoBytesFields(t, reflect.TypeOf(spec))
		encoded, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range [][]byte{
			[]byte("PRIVATE KEY"), keyDER,
			[]byte(base64.StdEncoding.EncodeToString(keyDER)), []byte(hex.EncodeToString(keyDER)),
		} {
			if bytes.Contains(encoded, secret) {
				t.Fatalf("%T carries key material", spec)
			}
		}
	}

	// Several resync periods later the unchanged resources keep their version.
	time.Sleep(100 * time.Millisecond)
	for _, before := range []resource.Resource{caRes, certRes} {
		after, err := st.Get(ctx, before.Metadata())
		if err != nil {
			t.Fatal(err)
		}
		if after.Metadata().Version().String() != before.Metadata().Version().String() {
			t.Fatalf("%s rewritten without a change", before.Metadata().ID())
		}
	}
}

// assertNoBytesFields fails when a status type could hold raw bytes.
func assertNoBytesFields(t *testing.T, typ reflect.Type) {
	t.Helper()
	for i := range typ.NumField() {
		field := typ.Field(i)
		if field.Type.Kind() == reflect.Slice && field.Type.Elem().Kind() == reflect.Uint8 {
			t.Fatalf("%s.%s is a byte field", typ.Name(), field.Name)
		}
	}
}

// A certificate whose material is gone loses its status.
func TestIssuerStatusDropsRevokedCertificates(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	iss, err := issuer.Open(issuer.Config{Dir: t.TempDir(), Name: "status-test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := iss.Ensure(ctx, certs.EnsureRequest{Name: "gone", DNSNames: []string{"gone.internal.test"}}); err != nil {
		t.Fatal(err)
	}
	st := state.WrapCore(inmem.NewState())
	startLoop(t, ctx, cancel, st, &issuerStatusController{issuers: []issuerMetadata{iss}, period: 10 * time.Millisecond})
	eventuallyTrue(t, ctx, "status of the issued certificate", func() bool {
		_, err := st.Get(ctx, metadata(issuedCertStatusType, "general/gone"))
		return err == nil
	})
	if err := iss.Revoke("gone"); err != nil {
		t.Fatal(err)
	}
	eventuallyTrue(t, ctx, "status of the revoked certificate removed", func() bool {
		_, err := st.Get(ctx, metadata(issuedCertStatusType, "general/gone"))
		return state.IsNotFoundError(err)
	})
}

// With the general issuer as the certificate controller's manager, removing
// undeclared certificates leaves the reserved control issuer untouched,
// even when both purposes hold a certificate with the same name.
func TestCertificateControllerNeverRevokesControlIdentities(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	storage := t.TempDir()
	general, err := issuer.Open(issuer.Config{Dir: issuer.DirFor(storage, issuer.PurposeGeneral), Name: "deployment"})
	if err != nil {
		t.Fatal(err)
	}
	control, err := issuer.Open(issuer.Config{Dir: issuer.DirFor(storage, issuer.PurposeControl), Name: "deployment", Purpose: issuer.PurposeControl})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := control.Ensure(ctx, certs.EnsureRequest{
		Name: "stale",
		URIs: []*url.URL{{Scheme: issuer.ControlURIScheme, Host: issuer.ControlURIHost, Path: "/v1/test/reconciler"}},
	}); err != nil {
		t.Fatal(err)
	}
	controlHeld, err := control.Held(ctx)
	if err != nil || !slices.Equal(controlHeld, []string{"stale"}) {
		t.Fatalf("control identities = %v, %v", controlHeld, err)
	}
	// An undeclared general certificate, so revocation demonstrably runs.
	if _, err := general.Ensure(ctx, certs.EnsureRequest{Name: "stale", DNSNames: []string{"stale.internal.test"}}); err != nil {
		t.Fatal(err)
	}

	st := state.WrapCore(inmem.NewState())
	g := &graph{
		dnsPlans: map[string]dnsPlan{"cf": {config: manifest.DNSProviderSpec{
			Type: "cloudflare", AllowedDomains: []string{"apps.example.test"},
			Cloudflare: &manifest.CloudflareDNSSpec{ZoneID: strings.Repeat("a", 32), Zone: "example.test"},
		}}},
		certificates: map[string]manifest.Certificate{"keep": {
			Metadata: manifest.Metadata{Name: "keep", Project: "prod"},
			Spec:     manifest.CertificateSpec{DNSNames: []string{"keep.apps.example.test"}, DNSProviderRef: manifest.NamedReference{Name: "cf"}},
		}},
	}
	source := sourceSpec{Revision: journal.Revision{Commit: strings.Repeat("a", 40), Generation: 1}, Fresh: true, graph: g}
	if err := st.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), source)); err != nil {
		t.Fatal(err)
	}
	startLoop(t, ctx, cancel, st, &certificateController{
		st: st, manager: general, metrics: telemetry.NewReconcile(),
		newProvider: func(string, manifest.DNSProviderSpec, policy.Revision) certmagic.DNSProvider {
			return noopDNSProvider{}
		},
	})
	eventuallyTrue(t, ctx, "declared certificate issued and undeclared one revoked", func() bool {
		held, err := general.Held(ctx)
		return err == nil && slices.Equal(held, []string{"keep"})
	})
	after, err := control.Held(ctx)
	if err != nil || !slices.Equal(after, controlHeld) {
		t.Fatalf("control identities after revocation = %v, %v; want %v", after, err, controlHeld)
	}
	for _, name := range after {
		if _, err := control.ReadProjection(ctx, name); err != nil {
			t.Fatalf("control identity %s lost its material: %v", name, err)
		}
	}
}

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
	"testing"
	"time"

	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/certs"
	"github.com/sphr2k/incus-ops/internal/issuer"
	"github.com/sphr2k/incus-ops/internal/material"
)

// The internal issuer serves the same seams as the ACME manager: the
// certificate controller's manager and material's certificate reader.
var (
	_ certificateManager         = (*issuer.Issuer)(nil)
	_ material.CertificateReader = (*issuer.Issuer)(nil)
)

// The issuer's COSI status carries CA and certificate metadata, and no byte
// of any private key, PEM or DER, in any encoding.
func TestIssuerStatusPublishesMetadataWithoutKeyMaterial(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	iss, err := issuer.Open(issuer.Config{Dir: t.TempDir(), Name: "status-test"})
	if err != nil {
		t.Fatal(err)
	}
	req := certs.EnsureRequest{
		Name:        "control-broker",
		DNSNames:    []string{"broker.internal.test"},
		IPAddresses: []net.IP{net.IPv4(192, 0, 2, 7)},
		URIs:        []*url.URL{{Scheme: "incus-ops", Host: "control", Path: "/v1/example/broker"}},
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
	loop, err := cosi.NewRuntime(st, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if err := loop.RegisterController(&issuerStatusController{issuer: iss}); err != nil {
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

	var caStatus IssuerStatus
	var certStatus IssuedCertificateStatus
	for {
		ca, caErr := st.Get(ctx, metadata(issuerStatusType, issuerStatusID))
		cert, certErr := st.Get(ctx, metadata(issuedCertStatusType, req.Name))
		if caErr == nil && certErr == nil {
			caStatus = *ca.(*issuerStatusResource).TypedSpec()
			certStatus = *cert.(*issuedCertStatusResource).TypedSpec()
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("issuer status never published")
		case <-time.After(10 * time.Millisecond):
		}
	}

	if want := iss.CA(); caStatus.Fingerprint != want.Fingerprint || caStatus.Generation != want.Generation || !caStatus.NotAfter.Equal(want.NotAfter) {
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
	loop, err := cosi.NewRuntime(st, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	ctrl := &issuerStatusController{issuer: iss, period: 10 * time.Millisecond}
	if err := loop.RegisterController(ctrl); err != nil {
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
	eventually := func(what string, cond func() bool) {
		t.Helper()
		for !cond() {
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	eventually("status of the issued certificate", func() bool {
		_, err := st.Get(ctx, metadata(issuedCertStatusType, "gone"))
		return err == nil
	})
	if err := iss.Revoke("gone"); err != nil {
		t.Fatal(err)
	}
	eventually("status of the revoked certificate removed", func() bool {
		_, err := st.Get(ctx, metadata(issuedCertStatusType, "gone"))
		return state.IsNotFoundError(err)
	})
}

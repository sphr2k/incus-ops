package issuer

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/certs"
)

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

func newClock() *clock { return &clock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)} }

func open(t *testing.T, dir string, c *clock) *Issuer {
	t.Helper()
	iss, err := Open(Config{Dir: dir, Name: "test", Now: c.Now})
	if err != nil {
		t.Fatal(err)
	}
	return iss
}

func serverRequest(name string) certs.EnsureRequest {
	return certs.EnsureRequest{
		Name:        name,
		DNSNames:    []string{"svc.internal.test"},
		IPAddresses: []net.IP{net.IPv4(192, 0, 2, 10)},
		URIs:        []*url.URL{{Scheme: "incus-ops", Host: "control", Path: "/v1/example"}},
		Usages:      []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		Lifetime:    30 * 24 * time.Hour,
		RenewBefore: 10 * 24 * time.Hour,
	}
}

func leafOf(t *testing.T, proj certs.Projection) (*x509.Certificate, *x509.CertPool) {
	t.Helper()
	pair, err := tls.X509KeyPair(proj.ChainPEM, proj.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	inter := x509.NewCertPool()
	for _, der := range pair.Certificate[1:] {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		inter.AddCert(cert)
	}
	return pair.Leaf, inter
}

func TestCAAndIssuedCertificatePersistAcrossReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), DirName)
	c := newClock()
	first := open(t, dir, c)
	issued, err := first.Ensure(t.Context(), serverRequest("svc"))
	if err != nil {
		t.Fatal(err)
	}
	if !issued.Changed {
		t.Fatal("first issuance must report a change")
	}

	second := open(t, dir, c)
	if first.CA() != second.CA() {
		t.Fatalf("reloaded CA differs: %+v vs %+v", first.CA(), second.CA())
	}
	again, err := second.Ensure(t.Context(), serverRequest("svc"))
	if err != nil {
		t.Fatal(err)
	}
	if again.Changed || again.Generation != issued.Generation {
		t.Fatalf("reload reissued a current certificate: %+v vs %+v", again, issued)
	}
	if string(first.TrustBundle().PEM()) != string(second.TrustBundle().PEM()) {
		t.Fatal("reloaded trust bundle differs")
	}
}

func TestOpenRejectsAnotherIssuersDirectory(t *testing.T) {
	dir := t.TempDir()
	open(t, dir, newClock())
	if _, err := Open(Config{Dir: dir, Name: "other", Now: newClock().Now}); err == nil {
		t.Fatal("opened a CA created under another issuer name")
	}
}

func TestOpenFailsClosedOnDamagedCAInsteadOfReplacingIt(t *testing.T) {
	dir := t.TempDir()
	open(t, dir, newClock())
	keyPath := filepath.Join(dir, caDir, interKeyFile)
	if err := os.WriteFile(keyPath, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Config{Dir: dir, Name: "test", Now: newClock().Now}); err == nil {
		t.Fatal("opened a CA with a damaged key")
	}
	if data, _ := os.ReadFile(keyPath); string(data) != "not a key" {
		t.Fatal("a damaged CA was replaced")
	}
}

func TestIssuedLeafCarriesExactlyTheRequestedIdentityAndVerifiesAgainstTheTrustBundle(t *testing.T) {
	c := newClock()
	iss := open(t, t.TempDir(), c)
	req := serverRequest("svc")
	if _, err := iss.Ensure(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	proj, err := iss.ReadProjection(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	leaf, inter := leafOf(t, proj)
	if !slices.Equal(leaf.DNSNames, req.DNSNames) || len(leaf.IPAddresses) != 1 || !leaf.IPAddresses[0].Equal(req.IPAddresses[0]) ||
		len(leaf.URIs) != 1 || leaf.URIs[0].String() != req.URIs[0].String() {
		t.Fatalf("leaf identities = %v %v %v", leaf.DNSNames, leaf.IPAddresses, leaf.URIs)
	}
	if !slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) || leaf.IsCA {
		t.Fatalf("leaf usages = %v, CA = %v", leaf.ExtKeyUsage, leaf.IsCA)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots: iss.TrustBundle().Pool(), Intermediates: inter, CurrentTime: c.now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, DNSName: "192.0.2.10",
	}); err != nil {
		t.Fatalf("leaf does not verify: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots: iss.TrustBundle().Pool(), Intermediates: inter, CurrentTime: c.now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err == nil {
		t.Fatal("a server leaf verified for client authentication")
	}
	if other := open(t, t.TempDir(), c); func() error {
		_, err := leaf.Verify(x509.VerifyOptions{Roots: other.TrustBundle().Pool(), Intermediates: inter, CurrentTime: c.now})
		return err
	}() == nil {
		t.Fatal("leaf verified against another issuer's roots")
	}
}

func TestLeafRenewsOnlyOnceItReachesRenewBefore(t *testing.T) {
	c := newClock()
	iss := open(t, t.TempDir(), c)
	req := serverRequest("svc")
	first, err := iss.Ensure(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	// Lifetime 30 days, renewBefore 10 days: day 19 reuses, day 20 renews.
	c.now = c.now.Add(19 * 24 * time.Hour)
	before, err := iss.Ensure(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if before.Changed || before.Generation != first.Generation {
		t.Fatal("renewed before the renewal threshold")
	}
	c.now = c.now.Add(24*time.Hour + time.Second)
	after, err := iss.Ensure(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !after.Changed || after.Generation == first.Generation || !after.NotAfter.After(first.NotAfter) {
		t.Fatalf("did not renew at the renewal threshold: %+v", after)
	}
}

func TestNeedsRenewalDefaultsToTwoThirdsOfTheLifetime(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	leaf := &x509.Certificate{NotBefore: start, NotAfter: start.Add(30 * time.Hour)}
	if NeedsRenewal(leaf, 0, start.Add(19*time.Hour)) {
		t.Fatal("renewal due before two thirds of the lifetime")
	}
	if !NeedsRenewal(leaf, 0, start.Add(20*time.Hour)) {
		t.Fatal("renewal not due at two thirds of the lifetime")
	}
	if !NeedsRenewal(leaf, 0, start.Add(-time.Minute)) {
		t.Fatal("a not yet valid leaf must be renewed")
	}
}

func TestChangedIdentityReissuesTheLeaf(t *testing.T) {
	iss := open(t, t.TempDir(), newClock())
	req := serverRequest("svc")
	first, err := iss.Ensure(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.URIs = []*url.URL{{Scheme: "incus-ops", Host: "control", Path: "/v1/other"}}
	second, err := iss.Ensure(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Changed || second.Generation == first.Generation {
		t.Fatal("a changed identity reused the old leaf")
	}
}

func TestIssuerEnforcesLifetimeLimits(t *testing.T) {
	c := newClock()
	iss := open(t, t.TempDir(), c)
	for name, mutate := range map[string]func(*certs.EnsureRequest){
		"above maximum":             func(r *certs.EnsureRequest) { r.Lifetime = DefaultMaxLifetime + time.Hour; r.RenewBefore = 0 },
		"below minimum":             func(r *certs.EnsureRequest) { r.Lifetime = MinLifetime / 2; r.RenewBefore = 0 },
		"negative":                  func(r *certs.EnsureRequest) { r.Lifetime = -time.Hour; r.RenewBefore = 0 },
		"renewBefore beyond expiry": func(r *certs.EnsureRequest) { r.Lifetime = 2 * time.Hour; r.RenewBefore = 2 * time.Hour },
	} {
		t.Run(name, func(t *testing.T) {
			req := serverRequest("svc")
			mutate(&req)
			if _, err := iss.Ensure(t.Context(), req); !errors.Is(err, ErrLifetime) {
				t.Fatalf("err = %v, want ErrLifetime", err)
			}
		})
	}
	req := serverRequest("svc")
	req.Lifetime, req.RenewBefore = 0, 0
	res, err := iss.Ensure(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.NotAfter.Sub(c.now); got != DefaultLifetime {
		t.Fatalf("default lifetime = %v, want %v", got, DefaultLifetime)
	}
}

func TestIssuerSignsOnlyServerAndClientUsages(t *testing.T) {
	iss := open(t, t.TempDir(), newClock())
	for name, mutate := range map[string]func(*certs.EnsureRequest){
		"code signing":  func(r *certs.EnsureRequest) { r.Usages = []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning} },
		"no identities": func(r *certs.EnsureRequest) { r.DNSNames, r.IPAddresses, r.URIs = nil, nil, nil },
		"relative uri":  func(r *certs.EnsureRequest) { r.URIs = []*url.URL{{Path: "relative"}} },
		"bad name":      func(r *certs.EnsureRequest) { r.Name = "../escape" },
	} {
		t.Run(name, func(t *testing.T) {
			req := serverRequest("svc")
			mutate(&req)
			if _, err := iss.Ensure(t.Context(), req); err == nil {
				t.Fatal("issuer signed an invalid request")
			}
		})
	}
}

func TestIssuerFilesArePrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), DirName)
	iss := open(t, dir, newClock())
	if _, err := iss.Ensure(t.Context(), serverRequest("svc")); err != nil {
		t.Fatal(err)
	}
	var files int
	if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if entry.IsDir() {
			want = 0o700
		} else {
			files++
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %v, want %v", path, info.Mode().Perm(), want)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Root and intermediate pairs plus one issued chain and key; no staging leftovers.
	if files != 6 {
		t.Fatalf("issuer holds %d files, want 6", files)
	}
}

func TestRevokeRemovesIssuedMaterialAndHeldTracksIt(t *testing.T) {
	iss := open(t, t.TempDir(), newClock())
	for _, name := range []string{"b", "a"} {
		if _, err := iss.Ensure(t.Context(), serverRequest(name)); err != nil {
			t.Fatal(err)
		}
	}
	held, err := iss.Held(t.Context())
	if err != nil || !slices.Equal(held, []string{"a", "b"}) {
		t.Fatalf("held = %v, %v", held, err)
	}
	if err := iss.Revoke("a"); err != nil {
		t.Fatal(err)
	}
	if err := iss.Revoke("a"); err != nil {
		t.Fatalf("revoking absent material failed: %v", err)
	}
	if _, err := iss.ReadProjection(t.Context(), "a"); !errors.Is(err, certs.ErrNotExported) {
		t.Fatalf("revoked certificate still projects: %v", err)
	}
	held, _ = iss.Held(t.Context())
	if !slices.Equal(held, []string{"b"}) {
		t.Fatalf("held after revoke = %v", held)
	}
}

func TestReadProjectionRefusesAnExpiredLeaf(t *testing.T) {
	c := newClock()
	iss := open(t, t.TempDir(), c)
	req := serverRequest("svc")
	req.Lifetime, req.RenewBefore = 2*time.Hour, 0
	if _, err := iss.Ensure(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	c.now = c.now.Add(3 * time.Hour)
	if _, err := iss.ReadProjection(t.Context(), "svc"); !errors.Is(err, certs.ErrInvalidExport) {
		t.Fatalf("expired leaf projected: %v", err)
	}
}

func TestTrustBundleHoldsOnlyTheCurrentRootUntilRotationExists(t *testing.T) {
	iss := open(t, t.TempDir(), newClock())
	bundle := iss.TrustBundle()
	if len(bundle.Current) != 1 || len(bundle.Previous) != 0 || !bundle.Current[0].IsCA {
		t.Fatalf("bundle = %d current, %d previous", len(bundle.Current), len(bundle.Previous))
	}
	ca := iss.CA()
	if ca.Fingerprint == "" || ca.Generation == "" || ca.NotAfter.IsZero() || ca.Name != "test" {
		t.Fatalf("CA metadata incomplete: %+v", ca)
	}
}

func TestDirForKeepsTheIssuerInsideTheCertificateStorage(t *testing.T) {
	if got := DirFor("/ops-certs/"); got != "/ops-certs/"+DirName {
		t.Fatalf("DirFor = %q", got)
	}
}

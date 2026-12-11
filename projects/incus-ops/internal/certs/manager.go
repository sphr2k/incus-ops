package certs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const renewalWindow = 30 * 24 * time.Hour

// Config configures the CertMagic DNS-01 manager inside reconcile.
// StorageDir (private retained ACME account/cert storage) and ExportDir
// (narrow read-only broker export boundary) MUST be distinct directories.
type Config struct {
	StorageDir          string
	ExportDir           string
	ACMECA              string
	ACMEEmail           string
	TrustedRoots        *x509.CertPool
	HTTPClient          *http.Client
	PropagationTimeout  time.Duration
	PropagationDelay    time.Duration
	SkipPropagationWait bool
	Logger              *zap.Logger
}

// EnsureRequest asks an issuer for one named certificate. The caller has
// authorized every name in it; an issuer signs exactly these names.
type EnsureRequest struct {
	Name        string
	DNSNames    []string
	DNSProvider certmagic.DNSProvider
	ForceRenew  bool

	// The fields below are honoured only by the internal issuer
	// (internal/issuer). The ACME manager rejects a request that sets any of
	// them, because a public CA cannot issue IP or URI identities with a
	// caller-chosen lifetime.
	IPAddresses []net.IP
	URIs        []*url.URL
	// Usages are the extended key usages; the internal issuer defaults to
	// server authentication.
	Usages []x509.ExtKeyUsage
	// Lifetime is the validity requested; zero takes the issuer default.
	Lifetime time.Duration
	// RenewBefore is how long before expiry the certificate is reissued;
	// zero renews two thirds through its lifetime.
	RenewBefore time.Duration
}

// ACMECompatible reports whether the request sets only fields the ACME
// manager can honour.
func (r EnsureRequest) ACMECompatible() bool {
	return len(r.IPAddresses) == 0 && len(r.URIs) == 0 && len(r.Usages) == 0 && r.Lifetime == 0 && r.RenewBefore == 0
}

type EnsureResult struct {
	Generation string
	NotAfter   time.Time
	SANs       []string
	Changed    bool
}

// Manager owns CertMagic issuance/renewal (DNS-01 only) and narrow export to
// the broker's read-only volume. Per-certificate locking ensures independent
// certificates make parallel progress without blocking each other.
type Manager struct {
	cfg      Config
	storage  certmagic.Storage
	exporter *Exporter
	logger   *zap.Logger

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// Projection is a coherent certificate chain and private key read directly from
// reconcile's private CertMagic storage for authorized workload material push.
type Projection struct {
	Generation string
	NotAfter   time.Time
	ChainPEM   []byte
	KeyPEM     []byte
}

func NewManager(cfg Config) (*Manager, error) {
	if !filepath.IsAbs(cfg.StorageDir) {
		return nil, errors.New("certificate storage directory must be an absolute path")
	}
	cleanStorage := filepath.Clean(cfg.StorageDir)
	var exporter *Exporter
	if cfg.ExportDir != "" {
		if !filepath.IsAbs(cfg.ExportDir) {
			return nil, errors.New("certificate export directory must be an absolute path")
		}
		cleanExport := filepath.Clean(cfg.ExportDir)
		if pathContains(cleanStorage, cleanExport) || pathContains(cleanExport, cleanStorage) {
			return nil, errors.New("certificate storage and broker export directories must be strictly separate")
		}
		var err error
		exporter, err = NewExporter(cleanExport)
		if err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(cleanStorage, 0o700); err != nil {
		return nil, err
	}
	if cfg.ACMECA == "" {
		cfg.ACMECA = certmagic.LetsEncryptProductionCA
	}
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Manager{
		cfg:      cfg,
		storage:  &certmagic.FileStorage{Path: cleanStorage},
		exporter: exporter,
		logger:   logger,
		locks:    make(map[string]*sync.Mutex),
	}, nil
}

// pathContains reports lexical containment, including equality.
func pathContains(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && filepath.IsLocal(rel)
}

func (m *Manager) lockFor(name string) func() {
	m.mu.Lock()
	mu := m.locks[name]
	if mu == nil {
		mu = &sync.Mutex{}
		m.locks[name] = mu
	}
	m.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

const storagePrefix = "incus-ops-certs"

func storageCertKey(name string) string { return storagePrefix + "/" + name + "/chain.pem" }
func storagePrivKey(name string) string { return storagePrefix + "/" + name + "/key.pem" }
func storageGenKey(name string) string  { return storagePrefix + "/" + name + "/generation" }

// Ensure issues or renews one multi-SAN certificate containing the exact declared
// DNSNames set using CertMagic DNS-01 only, persists it in private StorageDir,
// and exports matching chain/key to ExportDir.
func (m *Manager) Ensure(ctx context.Context, req EnsureRequest) (EnsureResult, error) {
	if !policy.ValidFileKey(req.Name) || len(req.DNSNames) == 0 || req.DNSProvider == nil {
		return EnsureResult{}, errors.New("invalid certificate request")
	}
	if !req.ACMECompatible() {
		return EnsureResult{}, errors.New("the ACME issuer issues DNS names with the CA's lifetime only")
	}
	unlock := m.lockFor(req.Name)
	defer unlock()

	names := slices.Clone(req.DNSNames)
	slices.Sort(names)

	// Reuse persisted certificate from StorageDir if valid, matching exact SANs,
	// and outside the renewal window (unless ForceRenew is requested).
	if !req.ForceRenew {
		if chainPEM, keyPEM, leaf, ok := m.loadReusable(ctx, req.Name, names); ok {
			defer clear(keyPEM)
			if m.exporter != nil {
				gen, notAfter, changed, err := m.exporter.Export(req.Name, chainPEM, keyPEM)
				if err != nil {
					return EnsureResult{}, err
				}
				return EnsureResult{Generation: gen, NotAfter: notAfter, SANs: names, Changed: changed}, nil
			}
			gen, err := m.ensureOpaqueGeneration(ctx, req.Name)
			if err != nil {
				return EnsureResult{}, err
			}
			return EnsureResult{Generation: gen, NotAfter: leaf.NotAfter.UTC(), SANs: names, Changed: false}, nil
		}
	}

	// Generate a fresh private key and single multi-SAN CSR covering all declared DNSNames.
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return EnsureResult{}, err
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		DNSNames: names,
	}, priv)
	if err != nil {
		return EnsureResult{}, err
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		return EnsureResult{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return EnsureResult{}, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	defer clear(keyPEM)

	issuer := m.newACMEIssuer(req.DNSProvider)
	issued, err := issuer.Issue(ctx, csr)
	if err != nil {
		return EnsureResult{}, err
	}
	chainPEM := issued.Certificate

	block, _ := pem.Decode(chainPEM)
	if block == nil {
		return EnsureResult{}, ErrInvalidExport
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return EnsureResult{}, ErrInvalidExport
	}
	gotSANs := slices.Clone(leaf.DNSNames)
	slices.Sort(gotSANs)
	if !slices.Equal(gotSANs, names) {
		return EnsureResult{}, errors.New("issued certificate SANs do not match declared dnsNames")
	}

	// Persist in CertMagic's private retained storage for restart recovery.
	if err := m.storage.Store(ctx, storageCertKey(req.Name), chainPEM); err != nil {
		return EnsureResult{}, err
	}
	if err := m.storage.Store(ctx, storagePrivKey(req.Name), keyPEM); err != nil {
		return EnsureResult{}, err
	}
	opaqueGen := "cert-" + uuid.NewString()
	if err := m.storage.Store(ctx, storageGenKey(req.Name), []byte(opaqueGen)); err != nil {
		return EnsureResult{}, err
	}

	if m.exporter != nil {
		gen, notAfter, changed, err := m.exporter.Export(req.Name, chainPEM, keyPEM)
		if err != nil {
			return EnsureResult{}, err
		}
		return EnsureResult{
			Generation: gen,
			NotAfter:   notAfter,
			SANs:       gotSANs,
			Changed:    changed,
		}, nil
	}
	return EnsureResult{
		Generation: opaqueGen,
		NotAfter:   leaf.NotAfter.UTC(),
		SANs:       gotSANs,
		Changed:    true,
	}, nil
}

func (m *Manager) ensureOpaqueGeneration(ctx context.Context, name string) (string, error) {
	if raw, err := m.storage.Load(ctx, storageGenKey(name)); err == nil {
		if gen := strings.TrimSpace(string(raw)); gen != "" {
			return gen, nil
		}
	}
	gen := "cert-" + uuid.NewString()
	if err := m.storage.Store(ctx, storageGenKey(name), []byte(gen)); err != nil {
		return "", err
	}
	return gen, nil
}

func (m *Manager) loadReusable(ctx context.Context, name string, wantSANs []string) ([]byte, []byte, *x509.Certificate, bool) {
	chainPEM, err := m.storage.Load(ctx, storageCertKey(name))
	if err != nil || len(chainPEM) == 0 {
		return nil, nil, nil, false
	}
	keyPEM, err := m.storage.Load(ctx, storagePrivKey(name))
	if err != nil || len(keyPEM) == 0 {
		return nil, nil, nil, false
	}
	pair, err := tls.X509KeyPair(chainPEM, keyPEM)
	if err != nil || len(pair.Certificate) == 0 {
		clear(keyPEM)
		return nil, nil, nil, false
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		clear(keyPEM)
		return nil, nil, nil, false
	}
	gotSANs := slices.Clone(leaf.DNSNames)
	slices.Sort(gotSANs)
	if !slices.Equal(gotSANs, wantSANs) || time.Until(leaf.NotAfter) <= renewalWindow {
		clear(keyPEM)
		return nil, nil, nil, false
	}
	return chainPEM, keyPEM, leaf, true
}

// ReadProjection reads a coherent, valid certificate chain and private key
// directly from reconcile's private CertMagic storage. The ACME account key
// remains strictly private to CertMagic and is never exposed.
func (m *Manager) ReadProjection(ctx context.Context, name string) (Projection, error) {
	if !policy.ValidFileKey(name) {
		return Projection{}, ErrInvalidExport
	}
	unlock := m.lockFor(name)
	defer unlock()

	chainPEM, err := m.storage.Load(ctx, storageCertKey(name))
	if err != nil || len(chainPEM) == 0 {
		return Projection{}, ErrNotExported
	}
	keyPEM, err := m.storage.Load(ctx, storagePrivKey(name))
	if err != nil || len(keyPEM) == 0 {
		return Projection{}, ErrNotExported
	}
	pair, err := tls.X509KeyPair(chainPEM, keyPEM)
	if err != nil || len(pair.Certificate) == 0 {
		clear(keyPEM)
		return Projection{}, ErrInvalidExport
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		clear(keyPEM)
		return Projection{}, ErrInvalidExport
	}
	if !time.Now().Before(leaf.NotAfter) {
		clear(keyPEM)
		return Projection{}, ErrInvalidExport
	}
	gen, err := m.ensureOpaqueGeneration(ctx, name)
	if err != nil {
		clear(keyPEM)
		return Projection{}, err
	}
	return Projection{
		Generation: gen,
		NotAfter:   leaf.NotAfter.UTC(),
		ChainPEM:   chainPEM,
		KeyPEM:     keyPEM,
	}, nil
}

// Revoke removes certificate material for a removed or revoked Certificate
// while preserving CertMagic's private ACME account key. Exported material is
// removed first so the broker stops serving it even if private storage cannot
// be cleaned. Every step is attempted; any failure is returned so the caller
// keeps its retry evidence. Revoking already absent material succeeds.
func (m *Manager) Revoke(name string) error {
	if !policy.ValidFileKey(name) {
		return ErrInvalidExport
	}
	unlock := m.lockFor(name)
	defer unlock()
	ctx := context.Background()
	var errs []error
	if m.exporter != nil {
		errs = append(errs, m.exporter.Revoke(name))
	}
	for _, key := range []string{storageCertKey(name), storagePrivKey(name), storageGenKey(name), storagePrefix + "/" + name} {
		errs = append(errs, m.storage.Delete(ctx, key))
	}
	return errors.Join(errs...)
}

// Held lists every certificate name that still has private or exported
// material, whether or not it is declared. Material is the durable evidence
// that a removed Certificate still needs revocation; it survives a restart.
func (m *Manager) Held(ctx context.Context) ([]string, error) {
	names := map[string]struct{}{}
	keys, err := m.storage.List(ctx, storagePrefix, false)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, key := range keys {
		names[path.Base(key)] = struct{}{}
	}
	if m.exporter != nil {
		exported, err := m.exporter.names()
		if err != nil {
			return nil, err
		}
		for _, name := range exported {
			names[name] = struct{}{}
		}
	}
	held := make([]string, 0, len(names))
	for name := range names {
		if policy.ValidFileKey(name) {
			held = append(held, name)
		}
	}
	slices.Sort(held)
	return held, nil
}

func (m *Manager) newACMEIssuer(provider certmagic.DNSProvider) *certmagic.ACMEIssuer {
	solver := &certmagic.DNS01Solver{
		DNSManager: certmagic.DNSManager{
			DNSProvider:        provider,
			PropagationTimeout: m.cfg.PropagationTimeout,
			PropagationDelay:   m.cfg.PropagationDelay,
		},
	}
	if m.cfg.SkipPropagationWait {
		solver.PropagationTimeout = -1
	}
	cfg := certmagic.NewDefault()
	cfg.Storage = m.storage
	cfg.Logger = m.logger
	cfg.OnDemand = nil // Explicitly forbidden: no on-demand issuance.

	return certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{
		CA:                      m.cfg.ACMECA,
		Email:                   m.cfg.ACMEEmail,
		Agreed:                  true,
		DisableHTTPChallenge:    true,
		DisableTLSALPNChallenge: true,
		DNS01Solver:             solver,
		TrustedRoots:            m.cfg.TrustedRoots,
		Logger:                  m.logger,
	})
}

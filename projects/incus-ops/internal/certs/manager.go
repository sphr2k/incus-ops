package certs

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/caddyserver/certmagic"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/policy"
)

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

type EnsureRequest struct {
	Name        string
	DNSNames    []string
	DNSProvider certmagic.DNSProvider
	ForceRenew  bool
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

func NewManager(cfg Config) (*Manager, error) {
	if !filepath.IsAbs(cfg.StorageDir) || !filepath.IsAbs(cfg.ExportDir) {
		return nil, errors.New("certificate storage and export directories must be absolute paths")
	}
	cleanStorage := filepath.Clean(cfg.StorageDir)
	cleanExport := filepath.Clean(cfg.ExportDir)
	if cleanStorage == cleanExport ||
		filepath.HasPrefix(cleanExport, cleanStorage+string(filepath.Separator)) ||
		filepath.HasPrefix(cleanStorage, cleanExport+string(filepath.Separator)) {
		return nil, errors.New("certificate storage and broker export directories must be strictly separate")
	}
	if err := os.MkdirAll(cleanStorage, 0o700); err != nil {
		return nil, err
	}
	exporter, err := NewExporter(cleanExport)
	if err != nil {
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

// Ensure issues or renews the certificate for the exact declared SANs using
// CertMagic DNS-01 only, verifies SANs, and exports matching chain/key to ExportDir.
func (m *Manager) Ensure(ctx context.Context, req EnsureRequest) (EnsureResult, error) {
	if !policy.ValidFileKey(req.Name) || len(req.DNSNames) == 0 || req.DNSProvider == nil {
		return EnsureResult{}, errors.New("invalid certificate request")
	}
	unlock := m.lockFor(req.Name)
	defer unlock()

	names := slices.Clone(req.DNSNames)
	slices.Sort(names)

	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) {
			return m.newCertMagicConfig(req.DNSProvider), nil
		},
		Logger: m.logger,
	})
	defer cache.Stop()

	magic := certmagic.New(cache, *m.newCertMagicConfig(req.DNSProvider))
	if req.ForceRenew {
		if err := magic.RenewCertSync(ctx, names[0], true); err != nil {
			// Fall through to ManageSync if not yet present in storage.
			if err := magic.ManageSync(ctx, names); err != nil {
				return EnsureResult{}, err
			}
		}
	} else {
		if err := magic.ManageSync(ctx, names); err != nil {
			return EnsureResult{}, err
		}
	}

	// Read the issued certificate and private key from CertMagic's private storage
	// for the primary SAN and verify exact SAN coverage.
	issuerKey := magic.Issuers[0].IssuerKey()
	certKey := certmagic.StorageKeys.SiteCert(issuerKey, names[0])
	privKey := certmagic.StorageKeys.SitePrivateKey(issuerKey, names[0])
	chainPEM, err := m.storage.Load(ctx, certKey)
	if err != nil {
		return EnsureResult{}, err
	}
	keyPEM, err := m.storage.Load(ctx, privKey)
	if err != nil {
		return EnsureResult{}, err
	}
	defer clear(keyPEM)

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

// Revoke removes exported material for a removed or revoked Certificate.
func (m *Manager) Revoke(name string) error {
	unlock := m.lockFor(name)
	defer unlock()
	return m.exporter.Revoke(name)
}

func (m *Manager) newCertMagicConfig(provider certmagic.DNSProvider) *certmagic.Config {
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

	issuer := certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{
		CA:                      m.cfg.ACMECA,
		Email:                   m.cfg.ACMEEmail,
		Agreed:                  true,
		DisableHTTPChallenge:    true,
		DisableTLSALPNChallenge: true,
		DNS01Solver:             solver,
		TrustedRoots:            m.cfg.TrustedRoots,
		Logger:                  m.logger,
	})
	cfg.Issuers = []certmagic.Issuer{issuer}
	return cfg
}

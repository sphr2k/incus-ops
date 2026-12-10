package certs

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

var (
	ErrInvalidExport = errors.New("invalid certificate export material")
	ErrNotExported   = errors.New("certificate is not exported")
)

// Exporter manages the narrow read-only export directory mounted by the broker.
// It writes only {certName}/{generation}/chain.pem, key.pem, and {certName}/current,
// strictly separated from CertMagic's private ACME account/storage directory.
type Exporter struct {
	dir string
}

func NewExporter(dir string) (*Exporter, error) {
	if !filepath.IsAbs(dir) {
		return nil, ErrInvalidExport
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	return &Exporter{dir: dir}, nil
}

// Export validates that chainPEM and keyPEM form a matching TLS keypair,
// writes them atomically under {certName}/{generation}/, and updates current.
func (e *Exporter) Export(name string, chainPEM, keyPEM []byte) (generation string, notAfter time.Time, changed bool, err error) {
	if !policy.ValidFileKey(name) || len(chainPEM) == 0 || len(keyPEM) == 0 ||
		len(chainPEM) > policy.MaxResolutionBody || len(keyPEM) > policy.MaxResolutionBody {
		return "", time.Time{}, false, ErrInvalidExport
	}
	pair, err := tls.X509KeyPair(chainPEM, keyPEM)
	if err != nil || len(pair.Certificate) == 0 {
		return "", time.Time{}, false, ErrInvalidExport
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return "", time.Time{}, false, ErrInvalidExport
	}
	notAfter = leaf.NotAfter.UTC()

	h := sha256.New()
	h.Write(chainPEM)
	h.Write([]byte{0})
	h.Write(keyPEM)
	generation = "gen-" + hex.EncodeToString(h.Sum(nil))[:16]

	exportRoot, err := os.OpenRoot(e.dir)
	if err != nil {
		return "", time.Time{}, false, err
	}
	defer func() { _ = exportRoot.Close() }()

	if err := exportRoot.Mkdir(name, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		return "", time.Time{}, false, err
	}
	certRoot, err := exportRoot.OpenRoot(name)
	if err != nil {
		return "", time.Time{}, false, err
	}
	defer func() { _ = certRoot.Close() }()

	if cur, readErr := policy.ReadFile(certRoot, "current", 128); readErr == nil && strings.TrimSpace(string(cur)) == generation {
		return generation, notAfter, false, nil
	}

	if err := certRoot.Mkdir(generation, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		return "", time.Time{}, false, err
	}
	genRoot, err := certRoot.OpenRoot(generation)
	if err != nil {
		return "", time.Time{}, false, err
	}
	defer func() { _ = genRoot.Close() }()

	if err := policy.WriteFile(genRoot, "chain.pem", chainPEM, 0o440); err != nil {
		return "", time.Time{}, false, err
	}
	if err := policy.WriteFile(genRoot, "key.pem", keyPEM, 0o440); err != nil {
		return "", time.Time{}, false, err
	}
	if err := policy.WriteFile(certRoot, "current", []byte(generation+"\n"), 0o440); err != nil {
		return "", time.Time{}, false, err
	}
	return generation, notAfter, true, nil
}

// Revoke removes exported certificate material so the broker immediately stops
// serving it for revoked or removed Certificate resources.
func (e *Exporter) Revoke(name string) error {
	if !policy.ValidFileKey(name) {
		return ErrInvalidExport
	}
	target := filepath.Join(e.dir, name)
	if err := os.RemoveAll(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// names lists the certificates that have exported material.
func (e *Exporter) names() ([]string, error) {
	entries, err := os.ReadDir(e.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names, nil
}

// ReadMetadata returns the current exported generation, expiry, and SANs without
// reading or returning any private key bytes.
func (e *Exporter) ReadMetadata(name string) (generation string, notAfter time.Time, sans []string, err error) {
	if !policy.ValidFileKey(name) {
		return "", time.Time{}, nil, ErrInvalidExport
	}
	exportRoot, err := os.OpenRoot(e.dir)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	defer func() { _ = exportRoot.Close() }()
	certRoot, err := exportRoot.OpenRoot(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", time.Time{}, nil, ErrNotExported
		}
		return "", time.Time{}, nil, err
	}
	defer func() { _ = certRoot.Close() }()
	cur, err := policy.ReadFile(certRoot, "current", 128)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", time.Time{}, nil, ErrNotExported
		}
		return "", time.Time{}, nil, err
	}
	generation = strings.TrimSpace(string(cur))
	if !policy.ValidFileKey(generation) {
		return "", time.Time{}, nil, ErrInvalidExport
	}
	genRoot, err := certRoot.OpenRoot(generation)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	defer func() { _ = genRoot.Close() }()
	chainPEM, err := policy.ReadFile(genRoot, "chain.pem", policy.MaxResolutionBody)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	block, _ := pem.Decode(chainPEM)
	if block == nil {
		return "", time.Time{}, nil, ErrInvalidExport
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", time.Time{}, nil, ErrInvalidExport
	}
	sans = slices.Clone(leaf.DNSNames)
	slices.Sort(sans)
	return generation, leaf.NotAfter.UTC(), sans, nil
}

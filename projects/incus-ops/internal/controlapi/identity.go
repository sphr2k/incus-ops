package controlapi

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"strings"
	"time"
)

const (
	identityDir  = "control-api"
	identityKey  = "server.key"
	identityCert = "server.crt"
)

// PublicKeyPin returns the lowercase hex SHA-256 of a certificate's
// SubjectPublicKeyInfo. Clients pin this value; it survives reissuing the
// certificate for the same key.
func PublicKeyPin(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

// NormalizePin accepts a pin with an optional "sha256:" prefix or colons.
func NormalizePin(value string) (string, bool) {
	value = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(value), "sha256:"))
	value = strings.ReplaceAll(value, ":", "")
	if len(value) != 64 {
		return "", false
	}
	if _, err := hex.DecodeString(value); err != nil {
		return "", false
	}
	return value, true
}

// LoadOrCreateIdentity returns the reconciler's control API server
// certificate. The key is generated once inside parent (a private,
// persistent directory) and never leaves it. The self-signed certificate is
// reissued when it nears expiry; its public key pin stays the same.
func LoadOrCreateIdentity(parent string, now time.Time) (tls.Certificate, string, error) {
	root, err := os.OpenRoot(parent)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	defer func() { _ = root.Close() }()
	if err := root.Mkdir(identityDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return tls.Certificate{}, "", err
	}
	info, err := root.Lstat(identityDir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return tls.Certificate{}, "", errors.New("control API identity directory must be a private directory")
	}
	dir, err := root.OpenRoot(identityDir)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	defer func() { _ = dir.Close() }()

	key, err := loadKey(dir)
	if errors.Is(err, os.ErrNotExist) {
		key, err = createKey(dir)
	}
	if err != nil {
		return tls.Certificate{}, "", err
	}
	certDER, err := loadCertificate(dir, key, now)
	if err != nil {
		certDER, err = issueCertificate(key, now)
		if err != nil {
			return tls.Certificate{}, "", err
		}
		if err := writeFile(dir, identityCert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0644); err != nil {
			return tls.Certificate{}, "", err
		}
	}
	leaf, err := x509.ParseCertificate(certDER)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	return tls.Certificate{Certificate: [][]byte{certDER}, PrivateKey: key, Leaf: leaf}, PublicKeyPin(leaf), nil
}

func loadKey(dir *os.Root) (*ecdsa.PrivateKey, error) {
	info, err := dir.Lstat(identityKey)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("control API server key must be a private regular file")
	}
	data, err := dir.ReadFile(identityKey)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "EC PRIVATE KEY" {
		return nil, errors.New("control API server key is invalid")
	}
	return x509.ParseECPrivateKey(block.Bytes)
}

func createKey(dir *os.Root) (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := writeFile(dir, identityKey, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0600); err != nil {
		return nil, err
	}
	return key, nil
}

func loadCertificate(dir *os.Root, key *ecdsa.PrivateKey, now time.Time) ([]byte, error) {
	data, err := dir.ReadFile(identityCert)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("invalid certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	public, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !public.Equal(&key.PublicKey) || now.Add(30*24*time.Hour).After(cert.NotAfter) || now.Before(cert.NotBefore) {
		return nil, errors.New("certificate must be reissued")
	}
	return block.Bytes, nil
}

func issueCertificate(key *ecdsa.PrivateKey, now time.Time) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "incus-ops control API"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(397 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	return x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
}

func writeFile(dir *os.Root, name string, data []byte, mode os.FileMode) error {
	temporary := name + ".tmp"
	_ = dir.Remove(temporary)
	file, err := dir.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return dir.Rename(temporary, name)
}

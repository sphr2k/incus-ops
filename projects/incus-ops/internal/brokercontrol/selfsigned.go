package brokercontrol

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Self-signed pinned control identities (ADR-042). A member broker and the
// reconciler each hold one Ed25519 key that never leaves its owner, and
// present a self-signed certificate derived from it. Each side accepts the
// other by the SHA-256 pin of that certificate, exchanged through the Incus
// file API; no CA, chain or clock takes part in the decision.
var (
	// The validity window is fixed so the certificate is a pure function
	// of the key and identity: the same key always yields the same pin.
	// 99991231235959Z is RFC 5280's "no well-defined expiration".
	selfSignedNotBefore = time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	selfSignedNotAfter  = time.Date(9999, time.December, 31, 23, 59, 59, 0, time.UTC)

	errControlKey  = errors.New("broker control key is missing, malformed or readable by others")
	errControlCert = errors.New("broker control certificate is not a self-signed certificate of the enrolled identity")
)

const (
	// MaxControlFile bounds every control certificate and pin file.
	MaxControlFile = 16 << 10
	pemCertificate = "CERTIFICATE"
	pemPrivateKey  = "PRIVATE KEY"
)

// SelfSignedIdentity returns the self-signed control certificate of id for
// key, with its PEM encoding. Ed25519 signatures are deterministic and every
// other field derives from the key and identity, so a kept key keeps its pin
// across restarts and rebuilds.
func SelfSignedIdentity(id PeerIdentity, key ed25519.PrivateKey) (tls.Certificate, []byte, error) {
	uri, err := id.URI()
	if err != nil || len(key) != ed25519.PrivateKeySize {
		return tls.Certificate{}, nil, errControlKey
	}
	public := key.Public().(ed25519.PublicKey)
	sum := sha256.Sum256(public)
	serial := new(big.Int).SetBytes(sum[:16])
	serial.Add(serial, big.NewInt(1))
	usage := x509.ExtKeyUsageServerAuth
	if id.Role == RoleReconciler {
		usage = x509.ExtKeyUsageClientAuth
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "incus-ops control " + string(id.Role)},
		NotBefore:             selfSignedNotBefore,
		NotAfter:              selfSignedNotAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{usage},
		BasicConstraintsValid: true,
		URIs:                  []*url.URL{uri},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	if err := id.VerifyCert(leaf); err != nil {
		return tls.Certificate{}, nil, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf},
		pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der}), nil
}

// PinOf returns the pin of a certificate's DER encoding.
func PinOf(der []byte) PeerPin { return sha256.Sum256(der) }

// PinnedCertificate parses the self-signed control certificate a peer
// published and returns its pin. The certificate must be exactly one PEM
// block, carry exactly the identity id with its role's usage and be signed
// by its own key. Its validity dates are not checked: the pin decides.
func PinnedCertificate(id PeerIdentity, data []byte) (PeerPin, error) {
	block, rest := pem.Decode(data)
	if block == nil || block.Type != pemCertificate || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return PeerPin{}, errControlCert
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil || len(leaf.ExtKeyUsage) == 0 || leaf.IsCA ||
		leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature) != nil {
		return PeerPin{}, errControlCert
	}
	if err := id.VerifyCert(leaf); err != nil {
		return PeerPin{}, errControlCert
	}
	return PinOf(leaf.Raw), nil
}

// LoadOrCreateControlKey returns the Ed25519 control key at path. The first
// call creates it with mode 0600 and publishes it by a link, so a key once
// written is never replaced. A key that is malformed or readable by group or
// others fails closed.
func LoadOrCreateControlKey(path string) (ed25519.PrivateKey, error) {
	key, err := LoadControlKey(path)
	if !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	_, generated, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(generated)
	if err != nil {
		return nil, err
	}
	encoded := pem.EncodeToMemory(&pem.Block{Type: pemPrivateKey, Bytes: der})
	defer clear(encoded)
	defer clear(der)
	temporary, err := writeTemporary(filepath.Dir(path), encoded, 0o600)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.Remove(temporary) }()
	// A concurrent first start may have won: link never replaces.
	if err := os.Link(temporary, path); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := syncDirectory(filepath.Dir(path)); err != nil {
		return nil, err
	}
	return LoadControlKey(path)
}

// ReconcilerKeyDirectory isolates the control identity from other certificate state.
const ReconcilerKeyDirectory = "incus-ops-control"

// ReconcilerKeyPath locates the private control key in retained storage.
func ReconcilerKeyPath(storage string) string {
	return filepath.Join(storage, ReconcilerKeyDirectory, "reconciler.key")
}

// LoadControlKey reads an existing private control key without creating it.
func LoadControlKey(path string) (ed25519.PrivateKey, error) {
	if !filepath.IsAbs(path) {
		return nil, errControlKey
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errControlKey
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxControlFile+1))
	if err != nil || len(data) > MaxControlFile {
		return nil, errControlKey
	}
	defer clear(data)
	block, rest := pem.Decode(data)
	if block == nil || block.Type != pemPrivateKey || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errControlKey
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	clear(block.Bytes)
	key, ok := parsed.(ed25519.PrivateKey)
	if err != nil || !ok {
		return nil, errControlKey
	}
	return key, nil
}

// WriteControlFile atomically replaces path with data and mode unless it
// already holds exactly that.
func WriteControlFile(path string, data []byte, mode os.FileMode) error {
	if !filepath.IsAbs(path) || len(data) > MaxControlFile {
		return errors.New("invalid broker control file")
	}
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, data) {
		if info, err := os.Stat(path); err == nil && info.Mode().Perm() == mode {
			return nil
		}
	}
	temporary, err := writeTemporary(filepath.Dir(path), data, mode)
	if err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func writeTemporary(dir string, data []byte, mode os.FileMode) (string, error) {
	file, err := os.CreateTemp(dir, ".control-*")
	if err != nil {
		return "", err
	}
	name := file.Name()
	_, writeErr := file.Write(data)
	chmodErr := file.Chmod(mode)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, chmodErr, syncErr, closeErr); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// EncodePins is the pin file format: one lowercase hex pin per line, sorted.
func EncodePins(pins []PeerPin) []byte {
	lines := make([]string, 0, len(pins))
	for _, pin := range pins {
		lines = append(lines, hex.EncodeToString(pin[:]))
	}
	slices.Sort(lines)
	lines = slices.Compact(lines)
	if len(lines) == 0 {
		return nil
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// ParsePins reads the pin file format. Anything but canonical lines fails.
func ParsePins(data []byte) ([]PeerPin, error) {
	if len(data) > MaxControlFile {
		return nil, errors.New("broker control pin file is too large")
	}
	var pins []PeerPin
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" && len(data) == 0 {
			break
		}
		var pin PeerPin
		if len(line) != hex.EncodedLen(len(pin)) || strings.ToLower(line) != line {
			return nil, errors.New("invalid broker control pin")
		}
		if _, err := hex.Decode(pin[:], []byte(line)); err != nil || pin == (PeerPin{}) {
			return nil, errors.New("invalid broker control pin")
		}
		pins = append(pins, pin)
	}
	return pins, nil
}

// PinsFile keeps a pinned trust's allowed peer pins equal to a pin file that
// another party replaces atomically. Reload rereads the file only when it
// changed; a file that cannot be read or parsed allows no peer at all.
type PinsFile struct {
	trust *PeerTrust
	path  string

	mu   sync.Mutex
	last os.FileInfo
}

// WatchPinsFile loads path into trust and makes trust reload it before it
// verifies any peer, during handshakes and on every request, so a replaced
// file takes effect at once. The first load must succeed.
func WatchPinsFile(trust *PeerTrust, path string) (*PinsFile, error) {
	if trust == nil || !trust.Pinned() || !filepath.IsAbs(path) {
		return nil, errors.New("a pin file needs a pinned trust and an absolute path")
	}
	f := &PinsFile{trust: trust, path: path}
	if err := f.load(); err != nil {
		return nil, err
	}
	trust.SetReload(f.Reload)
	return f, nil
}

// Reload applies the pin file if it changed since the last load.
func (f *PinsFile) Reload() {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, err := os.Stat(f.path)
	if err == nil && f.last != nil && os.SameFile(info, f.last) && info.Size() == f.last.Size() && info.ModTime().Equal(f.last.ModTime()) {
		return
	}
	if err := f.loadLocked(); err != nil {
		f.last = nil
		_ = f.trust.UpdatePins(nil)
	}
}

func (f *PinsFile) load() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loadLocked()
}

func (f *PinsFile) loadLocked() error {
	file, err := os.Open(f.path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("broker control pin file is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxControlFile+1))
	if err != nil {
		return err
	}
	pins, err := ParsePins(data)
	if err != nil {
		return err
	}
	if err := f.trust.UpdatePins(pins); err != nil {
		return err
	}
	f.last = info
	return nil
}

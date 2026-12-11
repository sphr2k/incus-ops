package brokercontrol

import (
	"crypto"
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
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// ControlCertValidity is the lifetime of an issued reconciler or broker
	// control identity.
	ControlCertValidity = 90 * 24 * time.Hour
	// ControlCertRenewBefore is how long before expiry an identity is reissued.
	ControlCertRenewBefore = 30 * 24 * time.Hour

	controlCAValidity = 10 * 365 * 24 * time.Hour
	controlClockSkew  = 5 * time.Minute
	controlCAName     = "incus-ops control CA "

	caCertFile         = "ca.crt"
	caKeyFile          = "ca.key"
	reconcilerBaseName = "reconciler"
	brokersDir         = "brokers"
	certSuffix         = ".crt"
	keySuffix          = ".key"
	previousSuffix     = ".prev.crt"
)

// Files staged into a member broker's TLS volume.
const (
	BrokerTLSCertFile = "broker.crt"
	BrokerTLSKeyFile  = "broker.key"
	BrokerTLSCAFile   = "ca.crt"
)

// Hex returns the pin in the form the runtime -control-*-pin flags accept.
func (p PeerPin) Hex() string { return hex.EncodeToString(p[:]) }

// ControlCredential is one issued control-plane identity with its key.
type ControlCredential struct {
	Identity    PeerIdentity
	Certificate tls.Certificate
	CertPEM     []byte
	KeyPEM      []byte
	// Pin is the current leaf's pin. Pins adds the replaced leaf's pin while a
	// rotation overlap is open; RetirePrevious closes it.
	Pin  PeerPin
	Pins []PeerPin
}

// ControlPKI is the deployment-scoped control-plane CA owned by the
// reconciler. It issues the reconciler client identity and one broker server
// identity per member enrollment, and keeps them under one private directory.
// Reissue keeps the identity and replaces the key.
type ControlPKI struct {
	dir        string
	deployment uuid.UUID
	ca         *x509.Certificate
	caKey      crypto.Signer
	caPEM      []byte

	mu sync.Mutex
}

// OpenControlPKI loads the CA kept in dir or creates it on first use. dir is
// created with mode 0700. A directory created for another deployment is
// rejected rather than reused.
func OpenControlPKI(dir string, deployment uuid.UUID, now time.Time) (*ControlPKI, error) {
	if deployment == uuid.Nil || !filepath.IsAbs(dir) {
		return nil, errors.New("control PKI requires a deployment and an absolute directory")
	}
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	if err := privateDir(filepath.Join(dir, brokersDir)); err != nil {
		return nil, err
	}
	p := &ControlPKI{dir: dir, deployment: deployment}
	certPEM, err := os.ReadFile(filepath.Join(dir, caCertFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return p, p.createCA(now)
	case err != nil:
		return nil, errors.New("cannot read the control CA")
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, caKeyFile))
	if err != nil {
		return nil, errors.New("cannot read the control CA key")
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil || pair.Leaf == nil || !pair.Leaf.IsCA {
		return nil, errors.New("the control CA certificate and key do not match")
	}
	if pair.Leaf.Subject.CommonName != controlCAName+deployment.String() {
		return nil, errors.New("the control PKI directory belongs to another deployment")
	}
	if !now.Before(pair.Leaf.NotAfter) {
		return nil, errors.New("the control CA has expired")
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, errors.New("the control CA key cannot sign")
	}
	p.ca, p.caKey, p.caPEM = pair.Leaf, signer, certPEM
	return p, nil
}

func (p *ControlPKI) createCA(now time.Time) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := randomSerial()
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: controlCAName + p.deployment.String()},
		NotBefore:             now.Add(-controlClockSkew),
		NotAfter:              now.Add(controlCAValidity),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return err
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}
	keyPEM, err := encodeKey(key)
	if err != nil {
		return err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	// The key goes first: a present certificate always has its key.
	if err := writeAtomic(filepath.Join(p.dir, caKeyFile), keyPEM, 0o600); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(p.dir, caCertFile), certPEM, 0o644); err != nil {
		return err
	}
	p.ca, p.caKey, p.caPEM = ca, key, certPEM
	return nil
}

// Deployment returns the deployment the CA is bound to.
func (p *ControlPKI) Deployment() uuid.UUID { return p.deployment }

// CAPEM returns the PEM-encoded control CA certificate.
func (p *ControlPKI) CAPEM() []byte { return slices.Clone(p.caPEM) }

// Roots returns a pool holding only the control CA.
func (p *ControlPKI) Roots() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(p.ca)
	return pool
}

// Reconciler returns the reconciler client identity, issuing or renewing it
// when it is missing, invalid or inside the renewal window.
func (p *ControlPKI) Reconciler(now time.Time) (ControlCredential, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ensure(ReconcilerIdentity(p.deployment), filepath.Join(p.dir, reconcilerBaseName), leafNames{}, now)
}

// Broker returns the server identity for one member enrollment, valid for
// the host of origin, the HTTPS origin the reconciler dials.
func (p *ControlPKI) Broker(enrollment uuid.UUID, origin string, now time.Time) (ControlCredential, error) {
	if enrollment == uuid.Nil {
		return ControlCredential{}, errors.New("broker control identity requires a member enrollment")
	}
	names, err := originNames(origin)
	if err != nil {
		return ControlCredential{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ensure(BrokerIdentity(p.deployment, enrollment), p.brokerBase(enrollment), names, now)
}

// RetirePrevious ends the rotation overlap of id: the replaced leaf's pin is
// no longer returned. Call it once the peer is observed on the new leaf.
func (p *ControlPKI) RetirePrevious(id PeerIdentity) error {
	if !id.Valid() || id.Deployment != p.deployment {
		return errors.New("control identity belongs to another deployment")
	}
	base := filepath.Join(p.dir, reconcilerBaseName)
	if id.Role == RoleBroker {
		base = p.brokerBase(id.Member)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := os.Remove(base + previousSuffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.New("cannot retire the previous control identity")
	}
	return syncDir(filepath.Dir(base))
}

// StagedFile is one file for a broker's TLS volume.
type StagedFile struct {
	Name string
	Mode fs.FileMode
	Data []byte
}

// MemberBrokerTLS is what one member broker and the reconciler need to
// authenticate each other.
type MemberBrokerTLS struct {
	// Files go into the broker's TLS volume.
	Files []StagedFile
	// ReconcilerPins are the broker's -control-reconciler-pin values.
	ReconcilerPins []PeerPin
	// Peer is the reconciler's view of the broker for NewMemberClients.
	Peer MemberPeer
}

// MemberBrokerTLS issues or reuses the broker identity of enrollment and
// returns its TLS volume file set together with the reconciler-side peer.
// Epoch and origin are passed through to the MemberPeer; the broker
// certificate is valid for the origin's host.
func (p *ControlPKI) MemberBrokerTLS(enrollment, epoch uuid.UUID, origin string, now time.Time) (MemberBrokerTLS, error) {
	if epoch == uuid.Nil {
		return MemberBrokerTLS{}, errors.New("broker control requires a policy epoch")
	}
	reconciler, err := p.Reconciler(now)
	if err != nil {
		return MemberBrokerTLS{}, err
	}
	broker, err := p.Broker(enrollment, origin, now)
	if err != nil {
		return MemberBrokerTLS{}, err
	}
	return MemberBrokerTLS{
		Files: []StagedFile{
			{Name: BrokerTLSCertFile, Mode: 0o644, Data: broker.CertPEM},
			{Name: BrokerTLSKeyFile, Mode: 0o600, Data: broker.KeyPEM},
			{Name: BrokerTLSCAFile, Mode: 0o644, Data: p.CAPEM()},
		},
		ReconcilerPins: slices.Clone(reconciler.Pins),
		Peer: MemberPeer{
			Deployment: p.deployment,
			Enrollment: enrollment,
			Epoch:      epoch,
			Origin:     origin,
			Pins:       slices.Clone(broker.Pins),
		},
	}, nil
}

// NeedsRenewal reports whether cert is not yet valid or expires within
// ControlCertRenewBefore of now.
func NeedsRenewal(cert *x509.Certificate, now time.Time) bool {
	return cert == nil || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter.Add(-ControlCertRenewBefore))
}

type leafNames struct {
	dns []string
	ips []net.IP
}

func (n leafNames) matches(cert *x509.Certificate) bool {
	if !slices.Equal(cert.DNSNames, n.dns) || len(cert.IPAddresses) != len(n.ips) {
		return false
	}
	for i, ip := range n.ips {
		if !cert.IPAddresses[i].Equal(ip) {
			return false
		}
	}
	return true
}

func originNames(origin string) (leafNames, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return leafNames{}, errors.New("broker control requires an HTTPS origin")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil {
		return leafNames{ips: []net.IP{ip}}, nil
	}
	return leafNames{dns: []string{u.Hostname()}}, nil
}

func (p *ControlPKI) brokerBase(enrollment uuid.UUID) string {
	return filepath.Join(p.dir, brokersDir, enrollment.String())
}

// ensure returns the stored leaf for id when it is still usable, otherwise
// issues a new key and certificate and keeps the replaced leaf for overlap.
func (p *ControlPKI) ensure(id PeerIdentity, base string, names leafNames, now time.Time) (ControlCredential, error) {
	certPEM, certErr := os.ReadFile(base + certSuffix)
	keyPEM, keyErr := os.ReadFile(base + keySuffix)
	if certErr == nil && keyErr == nil {
		if pair, err := tls.X509KeyPair(certPEM, keyPEM); err == nil && p.usable(id, pair.Leaf, names, now) {
			return p.credential(id, base, pair, certPEM, keyPEM, now), nil
		}
	}
	if certErr == nil {
		// Whatever the peer may still present stays pinned during the overlap.
		if err := writeAtomic(base+previousSuffix, certPEM, 0o644); err != nil {
			return ControlCredential{}, err
		}
	}
	certPEM, keyPEM, err := p.issue(id, names, now)
	if err != nil {
		return ControlCredential{}, err
	}
	if err := writeAtomic(base+keySuffix, keyPEM, 0o600); err != nil {
		return ControlCredential{}, err
	}
	if err := writeAtomic(base+certSuffix, certPEM, 0o644); err != nil {
		return ControlCredential{}, err
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return ControlCredential{}, err
	}
	return p.credential(id, base, pair, certPEM, keyPEM, now), nil
}

func (p *ControlPKI) usable(id PeerIdentity, leaf *x509.Certificate, names leafNames, now time.Time) bool {
	if leaf == nil || NeedsRenewal(leaf, now) || id.VerifyCert(leaf) != nil || !names.matches(leaf) {
		return false
	}
	_, err := leaf.Verify(x509.VerifyOptions{Roots: p.Roots(), CurrentTime: now, KeyUsages: leaf.ExtKeyUsage})
	return err == nil
}

func (p *ControlPKI) credential(id PeerIdentity, base string, pair tls.Certificate, certPEM, keyPEM []byte, now time.Time) ControlCredential {
	pin := PeerPin(sha256.Sum256(pair.Certificate[0]))
	pins := []PeerPin{pin}
	if prevPEM, err := os.ReadFile(base + previousSuffix); err == nil {
		if block, _ := pem.Decode(prevPEM); block != nil && block.Type == "CERTIFICATE" {
			prev, err := x509.ParseCertificate(block.Bytes)
			if err == nil && now.Before(prev.NotAfter) && id.VerifyCert(prev) == nil {
				if prevPin := PeerPin(sha256.Sum256(prev.Raw)); prevPin != pin {
					pins = append(pins, prevPin)
				}
			}
		}
	}
	return ControlCredential{Identity: id, Certificate: pair, CertPEM: certPEM, KeyPEM: keyPEM, Pin: pin, Pins: pins}
}

func (p *ControlPKI) issue(id PeerIdentity, names leafNames, now time.Time) (certPEM, keyPEM []byte, err error) {
	uri, err := id.URI()
	if err != nil {
		return nil, nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	usage := x509.ExtKeyUsageServerAuth
	if id.Role == RoleReconciler {
		usage = x509.ExtKeyUsageClientAuth
	}
	notAfter := now.Add(ControlCertValidity)
	if notAfter.After(p.ca.NotAfter) {
		notAfter = p.ca.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: string(id.Role)},
		NotBefore:             now.Add(-controlClockSkew),
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{usage},
		URIs:                  []*url.URL{uri},
		DNSNames:              names.dns,
		IPAddresses:           names.ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, key.Public(), p.caKey)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err = encodeKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyPEM, nil
}

func encodeKey(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

func randomSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
}

func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("cannot create the control PKI directory")
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return errors.New("the control PKI path is not a directory")
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return errors.New("cannot restrict the control PKI directory")
		}
	}
	return nil
}

// writeAtomic replaces path with data through a synced temporary file in the
// same directory, so readers see the old or the new content, never a part.
func writeAtomic(path string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".control-pki-*")
	if err != nil {
		return fmt.Errorf("cannot stage %s", filepath.Base(path))
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	_, writeErr := temp.Write(data)
	if err := errors.Join(temp.Chmod(mode), writeErr, temp.Sync(), temp.Close()); err != nil {
		return fmt.Errorf("cannot write %s", filepath.Base(path))
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return fmt.Errorf("cannot publish %s", filepath.Base(path))
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return errors.New("cannot sync the control PKI directory")
	}
	if err := errors.Join(d.Sync(), d.Close()); err != nil {
		return errors.New("cannot sync the control PKI directory")
	}
	return nil
}

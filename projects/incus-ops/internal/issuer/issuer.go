// Package issuer is the internal certificate issuer of the reconciler: a
// private two-tier CA (root and issuing intermediate) that signs leaf
// certificates for identities the caller has already authorized. It follows
// cert-manager's model (issuer, certificate request, issued certificate,
// renewBefore, trust bundle) and uses cert-manager's PKI helpers, copied into
// third_party/cert-manager-pki (ADR-041). incus-ops owns declaration,
// authorization, lifecycle, storage and delivery; this package only signs.
package issuer

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cert-manager/cert-manager/incus-ops-pki/pkg/util/pki"

	"github.com/sphr2k/incus-ops/internal/certs"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	// DefaultLifetime is the validity of a leaf whose request names none.
	DefaultLifetime = 30 * 24 * time.Hour
	// DefaultMaxLifetime caps every leaf lifetime unless Config says otherwise.
	DefaultMaxLifetime = 90 * 24 * time.Hour
	// MinLifetime is the shortest leaf lifetime the issuer signs.
	MinLifetime = time.Hour

	rootLifetime         = 10 * 365 * 24 * time.Hour
	intermediateLifetime = 5 * 365 * 24 * time.Hour
	// backdate tolerates clock skew between the issuer and relying parties.
	backdate = 5 * time.Minute

	// DirName is the issuer directory inside the retained certificate
	// storage, beside CertMagic's own trees.
	DirName = "incus-ops-issuer"

	caDir           = "ca"
	certificatesDir = "certificates"
	rootCertFile    = "root.crt"
	rootKeyFile     = "root.key"
	interCertFile   = "intermediate.crt"
	interKeyFile    = "intermediate.key"
	chainFile       = "chain.pem"
	keyFile         = "key.pem"
	tempPrefix      = ".tmp-"
	lockFile        = ".lock"
)

var (
	// ErrLifetime rejects a request outside the issuer's lifetime limits.
	ErrLifetime = errors.New("requested certificate lifetime is outside the issuer's limits")
	// ErrRequest rejects a request the issuer will not sign.
	ErrRequest = errors.New("invalid certificate request")
	// ErrReserved rejects a URI SAN outside the issuer purpose's identity
	// space: the control identity space for any other purpose, anything
	// else for the control purpose.
	ErrReserved = errors.New("certificate request names an identity reserved for another issuer purpose")
)

// Config configures one internal issuer.
type Config struct {
	// Dir is the absolute private directory of the issuer. DirFor derives
	// it from the CertMagic storage directory.
	Dir string
	// Name identifies the issuer, for example the deployment it serves. It
	// is bound into the CA subject; a directory created under another name
	// is rejected rather than reused.
	Name string
	// Purpose selects the CA and its name constraints; empty means
	// PurposeGeneral. A directory created for another purpose is rejected.
	Purpose Purpose
	// DefaultLifetime and MaxLifetime bound leaf lifetimes; zero takes the
	// package defaults.
	DefaultLifetime time.Duration
	MaxLifetime     time.Duration
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
}

// DirFor returns the directory of the purpose's issuer inside the retained
// CertMagic storage directory. It lives on the same private volume, with the
// same layout conventions, and CertMagic never reads it.
func DirFor(certStorageDir string, purpose Purpose) string {
	return filepath.Join(filepath.Clean(certStorageDir), DirName, string(purpose))
}

// Issuer is a private CA with one root and one issuing intermediate.
type Issuer struct {
	cfg          Config
	root         *x509.Certificate
	intermediate *x509.Certificate
	signer       crypto.Signer

	mu sync.Mutex
}

// Open loads the CA kept in cfg.Dir or creates it on first use. Creation is
// atomic: the CA appears complete or not at all. A present but damaged,
// foreign or expired CA fails closed and is never replaced, and so does a
// directory that holds issued certificates but no CA. Opening holds an
// exclusive file lock, so concurrent opens of one directory, in this or
// another process, never remove each other's staging files.
func Open(cfg Config) (*Issuer, error) {
	if cfg.Purpose == "" {
		cfg.Purpose = PurposeGeneral
	}
	if !filepath.IsAbs(cfg.Dir) || strings.TrimSpace(cfg.Name) == "" || !cfg.Purpose.valid() {
		return nil, errors.New("internal issuer requires an absolute directory, a name and a known purpose")
	}
	cfg.Dir = filepath.Clean(cfg.Dir)
	if cfg.DefaultLifetime == 0 {
		cfg.DefaultLifetime = DefaultLifetime
	}
	if cfg.MaxLifetime == 0 {
		cfg.MaxLifetime = DefaultMaxLifetime
	}
	if cfg.MaxLifetime < MinLifetime || cfg.DefaultLifetime < MinLifetime || cfg.DefaultLifetime > cfg.MaxLifetime {
		return nil, ErrLifetime
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if err := privateDir(cfg.Dir); err != nil {
		return nil, err
	}
	unlock, err := lockDir(cfg.Dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := removeStaging(cfg.Dir); err != nil {
		return nil, err
	}
	iss := &Issuer{cfg: cfg}
	err = iss.load()
	if errors.Is(err, fs.ErrNotExist) {
		issued, readErr := os.ReadDir(filepath.Join(cfg.Dir, certificatesDir))
		switch {
		case readErr == nil && len(issued) > 0:
			return nil, errors.New("the internal issuer CA is missing but issued certificates remain")
		case readErr != nil && !errors.Is(readErr, fs.ErrNotExist):
			return nil, errors.New("cannot read issued certificates")
		}
		if err := iss.bootstrap(); err != nil {
			return nil, err
		}
		err = iss.load()
	}
	if err != nil {
		return nil, err
	}
	if err := privateDir(filepath.Join(cfg.Dir, certificatesDir)); err != nil {
		return nil, err
	}
	return iss, nil
}

func (i *Issuer) now() time.Time { return i.cfg.Now().UTC() }

func (i *Issuer) rootCommonName() string {
	return "incus-ops " + i.cfg.Name + " " + string(i.cfg.Purpose) + " root CA"
}

func (i *Issuer) intermediateCommonName() string {
	return "incus-ops " + i.cfg.Name + " " + string(i.cfg.Purpose) + " issuing CA"
}

// Purpose reports the issuer's purpose.
func (i *Issuer) Purpose() Purpose { return i.cfg.Purpose }

// load reads and verifies the persisted CA. It returns fs.ErrNotExist only
// when no CA directory exists at all.
func (i *Issuer) load() error {
	dir := filepath.Join(i.cfg.Dir, caDir)
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fs.ErrNotExist
		}
		return errors.New("cannot read the internal issuer CA")
	}
	root, _, err := readPair(filepath.Join(dir, rootCertFile), filepath.Join(dir, rootKeyFile))
	if err != nil {
		return err
	}
	inter, signer, err := readPair(filepath.Join(dir, interCertFile), filepath.Join(dir, interKeyFile))
	if err != nil {
		return err
	}
	switch {
	case !root.IsCA || root.CheckSignatureFrom(root) != nil:
		return errors.New("the internal issuer root is not a self-signed CA")
	case !inter.IsCA || inter.CheckSignatureFrom(root) != nil:
		return errors.New("the internal issuer intermediate is not signed by its root")
	case root.Subject.CommonName != i.rootCommonName() || inter.Subject.CommonName != i.intermediateCommonName():
		return errors.New("the internal issuer directory belongs to another issuer or purpose")
	case root.MaxPathLen != 1, !inter.MaxPathLenZero, root.KeyUsage != caKeyUsage, inter.KeyUsage != caKeyUsage:
		return errors.New("the internal issuer CA has unexpected basic constraints or key usage")
	case !inter.PermittedDNSDomainsCritical ||
		!i.cfg.Purpose.constraints().equalTo(inter.PermittedURIDomains, inter.ExcludedURIDomains):
		return errors.New("the internal issuer intermediate lacks the name constraints of its purpose")
	case !i.now().Before(inter.NotAfter) || !i.now().Before(root.NotAfter):
		return errors.New("the internal issuer CA has expired")
	}
	i.root, i.intermediate, i.signer = root, inter, signer
	return nil
}

func readPair(certPath, keyPath string) (*x509.Certificate, crypto.Signer, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read %s", filepath.Base(certPath))
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read %s", filepath.Base(keyPath))
	}
	defer clear(keyPEM)
	cert, err := pki.DecodeX509CertificateBytes(certPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot parse %s", filepath.Base(certPath))
	}
	signer, err := pki.DecodePrivateKeyBytes(keyPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot parse %s", filepath.Base(keyPath))
	}
	if ok, err := pki.PublicKeyMatchesCertificate(signer.Public(), cert); err != nil || !ok {
		return nil, nil, fmt.Errorf("%s does not match its key", filepath.Base(certPath))
	}
	return cert, signer, nil
}

// bootstrap creates root and intermediate in a staging directory and
// publishes it with one rename.
func (i *Issuer) bootstrap() error {
	now := i.now()
	rootKey, err := pki.GenerateECPrivateKey(pki.ECCurve256)
	if err != nil {
		return err
	}
	rootPathLen := 1
	rootTmpl, err := caTemplate(i.rootCommonName(), rootKey, &rootPathLen, now, now.Add(rootLifetime))
	if err != nil {
		return err
	}
	_, root, err := pki.SignCertificate(rootTmpl, rootTmpl, rootKey.Public(), rootKey)
	if err != nil {
		return err
	}
	interKey, err := pki.GenerateECPrivateKey(pki.ECCurve256)
	if err != nil {
		return err
	}
	interPathLen := 0
	interTmpl, err := caTemplate(i.intermediateCommonName(), interKey, &interPathLen, now, minTime(now.Add(intermediateLifetime), root.NotAfter),
		nameConstraints(i.cfg.Purpose.constraints()))
	if err != nil {
		return err
	}
	_, inter, err := pki.SignCertificate(interTmpl, root, interKey.Public(), rootKey)
	if err != nil {
		return err
	}
	rootKeyPEM, err := pki.EncodePKCS8PrivateKey(rootKey)
	if err != nil {
		return err
	}
	defer clear(rootKeyPEM)
	interKeyPEM, err := pki.EncodePKCS8PrivateKey(interKey)
	if err != nil {
		return err
	}
	defer clear(interKeyPEM)
	rootPEM, err := pki.EncodeX509(root)
	if err != nil {
		return err
	}
	interPEM, err := pki.EncodeX509(inter)
	if err != nil {
		return err
	}

	staging, err := os.MkdirTemp(i.cfg.Dir, tempPrefix+caDir+"-")
	if err != nil {
		return errors.New("cannot stage the internal issuer CA")
	}
	defer func() { _ = os.RemoveAll(staging) }()
	// Keys first: a present certificate always has its key.
	for _, file := range []struct {
		name string
		data []byte
	}{{rootKeyFile, rootKeyPEM}, {interKeyFile, interKeyPEM}, {rootCertFile, rootPEM}, {interCertFile, interPEM}} {
		if err := writePrivate(filepath.Join(staging, file.name), file.data); err != nil {
			return err
		}
	}
	if err := syncDir(staging); err != nil {
		return err
	}
	if err := os.Rename(staging, filepath.Join(i.cfg.Dir, caDir)); err != nil {
		// Another opener published first; its CA wins and is loaded next.
		if _, statErr := os.Stat(filepath.Join(i.cfg.Dir, caDir)); statErr == nil {
			return nil
		}
		return errors.New("cannot publish the internal issuer CA")
	}
	return syncDir(i.cfg.Dir)
}

const caKeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign

func caTemplate(commonName string, key crypto.Signer, maxPathLen *int, notBefore, notAfter time.Time, extra ...pki.CertificateTemplateValidatorMutator) (*x509.Certificate, error) {
	csr, err := request(pkix.Name{Organization: []string{"incus-ops"}, CommonName: commonName}, nil, nil, nil, key)
	if err != nil {
		return nil, err
	}
	return pki.CertificateTemplateFromCSR(csr, append([]pki.CertificateTemplateValidatorMutator{
		validity(notBefore, notAfter),
		pki.CertificateTemplateValidateAndOverrideBasicConstraints(true, maxPathLen),
		pki.CertificateTemplateValidateAndOverrideKeyUsages(caKeyUsage, nil),
		serial(),
	}, extra...)...)
}

// nameConstraints puts the purpose's constraints on the intermediate as a
// critical extension, so relying parties reject a leaf outside them even if
// the issuer were asked to sign one.
func nameConstraints(c constraints) pki.CertificateTemplateValidatorMutator {
	return func(_ *x509.CertificateRequest, cert *x509.Certificate) error {
		cert.PermittedDNSDomainsCritical = true
		cert.PermittedURIDomains = slices.Clone(c.permittedURIDomains)
		cert.ExcludedURIDomains = slices.Clone(c.excludedURIDomains)
		return nil
	}
}

// request builds and self-signs the certificate request that carries the
// subject, identities and public key into cert-manager's template code.
func request(subject pkix.Name, dnsNames []string, ips []net.IP, uris []*url.URL, key crypto.Signer) (*x509.CertificateRequest, error) {
	der, err := pki.EncodeCSR(&x509.CertificateRequest{Subject: subject, DNSNames: dnsNames, IPAddresses: ips, URIs: uris}, key)
	if err != nil {
		return nil, err
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return nil, err
	}
	return csr, csr.CheckSignature()
}

// validity is the issuer's clock-driven replacement for
// pki.CertificateTemplateOverrideDuration, which reads time.Now itself.
func validity(notBefore, notAfter time.Time) pki.CertificateTemplateValidatorMutator {
	return func(_ *x509.CertificateRequest, cert *x509.Certificate) error {
		cert.NotBefore = notBefore.Add(-backdate)
		cert.NotAfter = notAfter
		return nil
	}
}

func serial() pki.CertificateTemplateValidatorMutator {
	return func(_ *x509.CertificateRequest, cert *x509.Certificate) error {
		n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
		cert.SerialNumber = n
		return err
	}
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// TrustBundle is the set of roots relying parties accept. Current holds the
// active root. Previous is reserved for the overlap window of a CA rotation
// (stage 2 of ADR-041); it is always empty until rotation exists.
type TrustBundle struct {
	Current  []*x509.Certificate
	Previous []*x509.Certificate
}

// Pool returns a pool with every root of the bundle.
func (b TrustBundle) Pool() *x509.CertPool {
	pool := x509.NewCertPool()
	for _, cert := range slices.Concat(b.Current, b.Previous) {
		pool.AddCert(cert)
	}
	return pool
}

// PEM encodes every root of the bundle, current roots first.
func (b TrustBundle) PEM() []byte {
	var out []byte
	for _, cert := range slices.Concat(b.Current, b.Previous) {
		data, err := pki.EncodeX509(cert)
		if err == nil {
			out = append(out, data...)
		}
	}
	return out
}

// TrustBundle returns the roots that verify certificates of this issuer.
func (i *Issuer) TrustBundle() TrustBundle {
	return TrustBundle{Current: []*x509.Certificate{i.root}}
}

// CAInfo is metadata about the CA; it never carries key material.
type CAInfo struct {
	Name    string
	Purpose Purpose
	// Fingerprint is the SHA-256 of the root certificate, hex encoded.
	Fingerprint string
	// NotAfter is when the CA stops issuing: the earlier of root and
	// intermediate expiry.
	NotAfter time.Time
	// Generation changes whenever root or intermediate change.
	Generation string
}

// CA reports the CA metadata.
func (i *Issuer) CA() CAInfo {
	fp := sha256.Sum256(i.root.Raw)
	gen := sha256.Sum256(slices.Concat(i.root.Raw, i.intermediate.Raw))
	return CAInfo{
		Name:        i.cfg.Name,
		Purpose:     i.cfg.Purpose,
		Fingerprint: hex.EncodeToString(fp[:]),
		NotAfter:    minTime(i.root.NotAfter, i.intermediate.NotAfter).UTC(),
		Generation:  "ca-" + hex.EncodeToString(gen[:16]),
	}
}

// CertificateInfo is metadata about one issued certificate; it never carries
// key material.
type CertificateInfo struct {
	Name        string
	CommonName  string
	DNSNames    []string
	IPAddresses []string
	URIs        []string
	NotAfter    time.Time
	Generation  string
}

func generation(leaf *x509.Certificate) string {
	sum := sha256.Sum256(leaf.Raw)
	return "issued-" + hex.EncodeToString(sum[:16])
}

func info(name string, leaf *x509.Certificate) CertificateInfo {
	return CertificateInfo{
		Name:        name,
		CommonName:  leaf.Subject.CommonName,
		DNSNames:    slices.Clone(leaf.DNSNames),
		IPAddresses: pki.IPAddressesToString(leaf.IPAddresses),
		URIs:        pki.URLsToString(leaf.URIs),
		NotAfter:    leaf.NotAfter.UTC(),
		Generation:  generation(leaf),
	}
}

// Certificates reports every issued certificate that still has material,
// read from its certificate file only.
func (i *Issuer) Certificates(ctx context.Context) ([]CertificateInfo, error) {
	names, err := i.Held(ctx)
	if err != nil {
		return nil, err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	result := make([]CertificateInfo, 0, len(names))
	for _, name := range names {
		chainPEM, err := os.ReadFile(filepath.Join(i.leafDir(name), chainFile))
		if err != nil {
			continue
		}
		chain, err := pki.DecodeX509CertificateChainBytes(chainPEM)
		if err != nil {
			continue
		}
		result = append(result, info(name, chain[0]))
	}
	return result, nil
}

func (i *Issuer) leafDir(name string) string {
	return filepath.Join(i.cfg.Dir, certificatesDir, name)
}

// leafSpec is a validated request.
type leafSpec struct {
	name        string
	dnsNames    []string
	ips         []net.IP
	uris        []*url.URL
	usages      []x509.ExtKeyUsage
	lifetime    time.Duration
	renewBefore time.Duration
}

func (i *Issuer) validate(req certs.EnsureRequest) (leafSpec, error) {
	spec := leafSpec{
		name:        req.Name,
		dnsNames:    slices.Sorted(slices.Values(req.DNSNames)),
		lifetime:    req.Lifetime,
		renewBefore: req.RenewBefore,
		usages:      slices.Clone(req.Usages),
	}
	if !policy.ValidFileKey(req.Name) || len(req.DNSNames)+len(req.IPAddresses)+len(req.URIs) == 0 {
		return leafSpec{}, ErrRequest
	}
	for idx, name := range spec.dnsNames {
		// Wildcards are never signed: no internal consumer needs one and
		// a wildcard would vouch for names nobody authorized.
		if !validDNSName(name) || (idx > 0 && spec.dnsNames[idx-1] == name) {
			return leafSpec{}, ErrRequest
		}
	}
	for _, ip := range req.IPAddresses {
		if ip == nil || (ip.To4() == nil && ip.To16() == nil) {
			return leafSpec{}, ErrRequest
		}
		spec.ips = append(spec.ips, slices.Clone(ip))
	}
	slices.SortFunc(spec.ips, func(a, b net.IP) int { return bytes.Compare(a.To16(), b.To16()) })
	for _, u := range req.URIs {
		if u == nil || u.Scheme == "" || u.Host == "" || u.Opaque != "" || u.User != nil {
			return leafSpec{}, ErrRequest
		}
		clone := *u
		spec.uris = append(spec.uris, &clone)
	}
	if !i.cfg.Purpose.allowsURIs(spec.uris) {
		return leafSpec{}, ErrReserved
	}
	if len(spec.usages) == 0 {
		spec.usages = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}
	for idx, usage := range spec.usages {
		if (usage != x509.ExtKeyUsageServerAuth && usage != x509.ExtKeyUsageClientAuth) || slices.Contains(spec.usages[:idx], usage) {
			return leafSpec{}, ErrRequest
		}
	}
	slices.Sort(spec.usages)
	if spec.lifetime == 0 {
		spec.lifetime = i.cfg.DefaultLifetime
	}
	if spec.lifetime < MinLifetime || spec.lifetime > i.cfg.MaxLifetime {
		return leafSpec{}, ErrLifetime
	}
	if spec.renewBefore < 0 || spec.renewBefore >= spec.lifetime {
		return leafSpec{}, ErrLifetime
	}
	return spec, nil
}

// NeedsRenewal reports whether leaf is not yet valid or has reached its
// renewal time: renewBefore ahead of expiry, or two thirds through its
// lifetime when renewBefore is zero (cert-manager's RenewalTime).
func NeedsRenewal(leaf *x509.Certificate, renewBefore time.Duration, now time.Time) bool {
	return leaf == nil || now.Before(leaf.NotBefore) || !now.Before(pki.RenewalTime(leaf.NotBefore, leaf.NotAfter, renewBefore, 0))
}

// matches reports whether leaf carries exactly the identities and usages of
// spec and no longer a lifetime than spec allows.
func (s leafSpec) matches(leaf *x509.Certificate) bool {
	sortedStrings := func(values []string) []string { return slices.Sorted(slices.Values(values)) }
	return slices.Equal(sortedStrings(leaf.DNSNames), s.dnsNames) &&
		slices.Equal(sortedStrings(pki.URLsToString(leaf.URIs)), sortedStrings(pki.URLsToString(s.uris))) &&
		slices.Equal(sortedStrings(ipStrings(leaf.IPAddresses)), sortedStrings(ipStrings(s.ips))) &&
		slices.Equal(slices.Sorted(slices.Values(leaf.ExtKeyUsage)), s.usages) &&
		leaf.NotAfter.Sub(leaf.NotBefore) <= s.lifetime+backdate
}

// ipStrings normalizes IPv4 addresses in either length to one form.
func ipStrings(ips []net.IP) []string {
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		out = append(out, ip.String())
	}
	return out
}

// Ensure issues or renews the named certificate for exactly the requested
// identities. A stored certificate is reused while it matches the request,
// chains to the current CA and has not reached its renewal time. The
// DNSProvider of the request is ignored: the internal issuer solves no
// challenge, the caller has authorized every identity.
func (i *Issuer) Ensure(ctx context.Context, req certs.EnsureRequest) (certs.EnsureResult, error) {
	spec, err := i.validate(req)
	if err != nil {
		return certs.EnsureResult{}, err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	now := i.now()
	if !req.ForceRenew {
		if leaf, err := i.loadLeaf(spec.name, now); err == nil && spec.matches(leaf) && !NeedsRenewal(leaf, spec.renewBefore, now) {
			return result(leaf, false), nil
		}
	}
	if err := ctx.Err(); err != nil {
		return certs.EnsureResult{}, err
	}
	leaf, err := i.issue(spec, now)
	if err != nil {
		return certs.EnsureResult{}, err
	}
	return result(leaf, true), nil
}

func result(leaf *x509.Certificate, changed bool) certs.EnsureResult {
	sans := slices.Concat(leaf.DNSNames, pki.IPAddressesToString(leaf.IPAddresses), pki.URLsToString(leaf.URIs))
	return certs.EnsureResult{Generation: generation(leaf), NotAfter: leaf.NotAfter.UTC(), SANs: sans, Changed: changed}
}

func (i *Issuer) issue(spec leafSpec, now time.Time) (*x509.Certificate, error) {
	key, err := pki.GenerateECPrivateKey(pki.ECCurve256)
	if err != nil {
		return nil, err
	}
	csr, err := request(pkix.Name{CommonName: spec.name}, spec.dnsNames, spec.ips, spec.uris, key)
	if err != nil {
		return nil, err
	}
	notAfter := minTime(now.Add(spec.lifetime), i.intermediate.NotAfter)
	if !notAfter.After(now) {
		return nil, errors.New("the internal issuer CA has expired")
	}
	tmpl, err := pki.CertificateTemplateFromCSR(csr,
		validity(now, notAfter),
		pki.CertificateTemplateValidateAndOverrideBasicConstraints(false, nil),
		pki.CertificateTemplateValidateAndOverrideKeyUsages(x509.KeyUsageDigitalSignature, spec.usages),
		serial(),
	)
	if err != nil {
		return nil, err
	}
	bundle, err := pki.SignCSRTemplate([]*x509.Certificate{i.intermediate, i.root}, i.signer, tmpl)
	if err != nil {
		return nil, err
	}
	keyPEM, err := pki.EncodePKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	defer clear(keyPEM)
	dir := i.leafDir(spec.name)
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	// The key goes first; a crash between the two writes leaves a pair
	// that does not match, which reads as absent and is reissued.
	if err := writePrivate(filepath.Join(dir, keyFile), keyPEM); err != nil {
		return nil, err
	}
	if err := writePrivate(filepath.Join(dir, chainFile), bundle.ChainPEM); err != nil {
		return nil, err
	}
	chain, err := pki.DecodeX509CertificateChainBytes(bundle.ChainPEM)
	if err != nil {
		return nil, err
	}
	return chain[0], nil
}

// loadLeaf returns the stored leaf when its pair matches and its chain
// verifies against the current CA at now.
func (i *Issuer) loadLeaf(name string, now time.Time) (*x509.Certificate, error) {
	_, keyPEM, pair, err := i.readPair(name)
	if err != nil {
		return nil, err
	}
	clear(keyPEM)
	return i.verify(pair, now)
}

func (i *Issuer) readPair(name string) (chainPEM, keyPEM []byte, pair tls.Certificate, err error) {
	dir := i.leafDir(name)
	chainPEM, err = os.ReadFile(filepath.Join(dir, chainFile))
	if err != nil || len(chainPEM) == 0 {
		return nil, nil, tls.Certificate{}, certs.ErrNotExported
	}
	keyPEM, err = os.ReadFile(filepath.Join(dir, keyFile))
	if err != nil || len(keyPEM) == 0 {
		return nil, nil, tls.Certificate{}, certs.ErrNotExported
	}
	pair, err = tls.X509KeyPair(chainPEM, keyPEM)
	if err != nil || pair.Leaf == nil {
		clear(keyPEM)
		return nil, nil, tls.Certificate{}, certs.ErrInvalidExport
	}
	return chainPEM, keyPEM, pair, nil
}

func (i *Issuer) verify(pair tls.Certificate, now time.Time) (*x509.Certificate, error) {
	intermediates := x509.NewCertPool()
	for _, der := range pair.Certificate[1:] {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, certs.ErrInvalidExport
		}
		intermediates.AddCert(cert)
	}
	if _, err := pair.Leaf.Verify(x509.VerifyOptions{
		Roots: i.TrustBundle().Pool(), Intermediates: intermediates, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		return nil, certs.ErrInvalidExport
	}
	return pair.Leaf, nil
}

// ReadProjection returns the chain (leaf and intermediate) and key of a
// current issued certificate for authorized material delivery.
func (i *Issuer) ReadProjection(_ context.Context, name string) (certs.Projection, error) {
	if !policy.ValidFileKey(name) {
		return certs.Projection{}, certs.ErrInvalidExport
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	chainPEM, keyPEM, pair, err := i.readPair(name)
	if err != nil {
		return certs.Projection{}, err
	}
	leaf, err := i.verify(pair, i.now())
	if err != nil {
		clear(keyPEM)
		return certs.Projection{}, err
	}
	return certs.Projection{Generation: generation(leaf), NotAfter: leaf.NotAfter.UTC(), ChainPEM: chainPEM, KeyPEM: keyPEM}, nil
}

// Revoke removes the material of a certificate. Absent material succeeds.
func (i *Issuer) Revoke(name string) error {
	if !policy.ValidFileKey(name) {
		return certs.ErrInvalidExport
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := os.RemoveAll(i.leafDir(name)); err != nil {
		return errors.New("cannot remove issued certificate material")
	}
	return syncDir(filepath.Join(i.cfg.Dir, certificatesDir))
}

// Held lists every certificate that still has material.
func (i *Issuer) Held(context.Context) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(i.cfg.Dir, certificatesDir))
	if err != nil {
		return nil, errors.New("cannot list issued certificates")
	}
	var held []string
	for _, entry := range entries {
		if entry.IsDir() && policy.ValidFileKey(entry.Name()) {
			held = append(held, entry.Name())
		}
	}
	slices.Sort(held)
	return held, nil
}

// Package enrollment sets up the first pinned Incus API access on Kairos.
package enrollment

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
)

type Options struct {
	SSHHost, SSHUser, SSHKey, KnownHosts string
	SSHPort                              int
	Endpoint, Listener                   string
	ClientCert, ClientKey, ServerPin     string
	Name                                 string
}

var enrollmentName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

func (cfg Options) Validate() error {
	if cfg.SSHHost == "" || !enrollmentName.MatchString(cfg.SSHUser) || !enrollmentName.MatchString(cfg.Name) ||
		cfg.SSHPort < 1 || cfg.SSHPort > 65535 {
		return errors.New("enrollment requires an SSH host, user, port and valid certificate name")
	}
	for _, path := range []string{cfg.KnownHosts, cfg.ClientCert, cfg.ClientKey, cfg.ServerPin} {
		if !filepath.IsAbs(path) {
			return errors.New("known_hosts, operator TLS inputs and server pin paths must be absolute")
		}
	}
	host, port, err := net.SplitHostPort(cfg.Listener)
	addr, addressErr := netip.ParseAddr(host)
	number, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || addressErr != nil || portErr != nil || number == 0 ||
		(!addr.IsPrivate() && !addr.IsLoopback() && !netip.MustParsePrefix("100.64.0.0/10").Contains(addr)) {
		return errors.New("listener must be a specific private IP address and port")
	}
	endpoint, err := url.Parse(cfg.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.Port() != port ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" ||
		(endpoint.EscapedPath() != "" && endpoint.EscapedPath() != "/") {
		return errors.New("enrollment requires an Incus HTTPS origin with the listener port")
	}
	return nil
}


// Change describes one read-only or planned mutation for initial Incus API access.
type Change struct {
	Resource string   `json:"resource" yaml:"resource"`
	Action   string   `json:"action" yaml:"action"`
	Details  []string `json:"details,omitempty" yaml:"details,omitempty"`
	Blocker  string   `json:"blocker,omitempty" yaml:"blocker,omitempty"`
}

// Review captures the read-only plan for establishing pinned Incus HTTPS API access.
type Review struct {
	SSHHost           string   `json:"sshHost" yaml:"sshHost"`
	Endpoint          string   `json:"endpoint" yaml:"endpoint"`
	Listener          string   `json:"listener" yaml:"listener"`
	Name              string   `json:"name" yaml:"name"`
	ServerPin         string   `json:"serverPin" yaml:"serverPin"`
	ServerFingerprint string   `json:"serverFingerprint" yaml:"serverFingerprint"`
	Changes           []Change `json:"changes" yaml:"changes"`
	Blocked           bool     `json:"blocked" yaml:"blocked"`
}

// Plan validates local TLS inputs, verifies Rig SSH and local Incus socket
// access, and computes the exact changes without mutating the host or pin file.
func Plan(ctx context.Context, cfg Options) (Review, error) {
	if err := cfg.Validate(); err != nil {
		return Review{}, err
	}
	certPEM, err := readInput(cfg.ClientCert, false)
	if err != nil {
		return Review{}, errors.New("cannot read the public Incus operator certificate")
	}
	keyPEM, err := readInput(cfg.ClientKey, true)
	if err != nil {
		return Review{}, errors.New("cannot read the private Incus operator key")
	}
	defer clear(keyPEM)
	operator, err := parseCertificate(certPEM)
	if err != nil {
		return Review{}, errors.New("invalid or expired Incus operator certificate")
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return Review{}, errors.New("the Incus operator certificate and key do not match")
	}
	knownPin, err := readInput(cfg.ServerPin, false)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Review{}, errors.New("cannot read the existing Incus server pin")
	}
	if len(knownPin) == 0 {
		if info, statErr := os.Stat(filepath.Dir(cfg.ServerPin)); statErr != nil || !info.IsDir() {
			return Review{}, errors.New("server pin parent directory does not exist")
		}
	}
	remote, closeRemote, err := connectRig(ctx, cfg)
	if err != nil {
		return Review{}, err
	}
	defer closeRemote()
	return inspect(ctx, remote, cfg, operator, knownPin)
}

func inspect(ctx context.Context, local localAPI, cfg Options, operator *x509.Certificate, knownPin []byte) (Review, error) {
	var server api.Server
	_, err := local.request(ctx, http.MethodGet, "/1.0", "", nil, &server)
	if err != nil || server.Auth != "trusted" || server.Environment.ServerClustered {
		return Review{}, errors.New("enrollment requires a trusted local socket on a standalone Incus server")
	}
	pin := []byte(server.Environment.Certificate)
	remoteCert, err := parseCertificate(pin)
	if err != nil {
		return Review{}, errors.New("the Incus local API did not return a valid server certificate")
	}
	pinSum := sha256.Sum256(remoteCert.Raw)
	review := Review{
		SSHHost:           cfg.SSHHost,
		Endpoint:          cfg.Endpoint,
		Listener:          cfg.Listener,
		Name:              cfg.Name,
		ServerPin:         cfg.ServerPin,
		ServerFingerprint: "sha256:" + hex.EncodeToString(pinSum[:]),
	}

	// 1. Server pin state
	pinChange := Change{Resource: "ServerPin " + cfg.ServerPin}
	if len(knownPin) == 0 {
		pinChange.Action = "create"
		pinChange.Details = []string{"write server certificate pin (" + review.ServerFingerprint + ")"}
	} else {
		known, err := parseCertificate(knownPin)
		if err != nil || !known.Equal(remoteCert) {
			pinChange.Action = "blocked"
			pinChange.Blocker = "the authenticated host returned a different Incus server certificate"
			review.Blocked = true
		} else {
			pinChange.Action = "unchanged"
			pinChange.Details = []string{"existing pin matches " + review.ServerFingerprint}
		}
	}
	review.Changes = append(review.Changes, pinChange)

	// 2. Trust store state
	var entries []api.Certificate
	_, err = local.request(ctx, http.MethodGet, "/1.0/certificates?recursion=1", "", nil, &entries)
	if err != nil || entries == nil {
		return Review{}, errors.New("cannot read the local Incus trust store")
	}
	opSum := sha256.Sum256(operator.Raw)
	expectedFP := hex.EncodeToString(opSum[:])
	trustChange := Change{Resource: "TrustCertificate " + cfg.Name}
	var matched bool
	for _, entry := range entries {
		if entry.Fingerprint == expectedFP {
			if entry.Restricted || entry.Type != "client" {
				trustChange.Action = "blocked"
				trustChange.Blocker = "operator certificate already has a different Incus authorization"
				review.Blocked = true
			} else {
				matched = true
			}
		} else if entry.Name == cfg.Name {
			trustChange.Action = "blocked"
			trustChange.Blocker = "operator certificate name is already in use"
			review.Blocked = true
		}
	}
	if trustChange.Action == "" {
		if matched {
			trustChange.Action = "unchanged"
			trustChange.Details = []string{"fingerprint " + expectedFP[:16] + "... already trusted"}
		} else {
			trustChange.Action = "create"
			trustChange.Details = []string{"add unrestricted client certificate " + expectedFP[:16] + "..."}
		}
	}
	review.Changes = append(review.Changes, trustChange)

	// 3. HTTPS listener state
	listenerChange := Change{Resource: "HTTPSListener core.https_address"}
	switch existing := server.Config["core.https_address"]; existing {
	case cfg.Listener:
		listenerChange.Action = "unchanged"
		listenerChange.Details = []string{"core.https_address=" + cfg.Listener}
	case "":
		listenerChange.Action = "update"
		listenerChange.Details = []string{fmt.Sprintf("core.https_address: %q -> %q", "", cfg.Listener)}
	default:
		listenerChange.Action = "blocked"
		listenerChange.Blocker = fmt.Sprintf("the existing Incus HTTPS listener (%s) differs from the requested listener (%s)", existing, cfg.Listener)
		review.Blocked = true
	}
	review.Changes = append(review.Changes, listenerChange)

	return review, nil
}

// Run verifies existing local TLS inputs and uses Rig only for the initial
// server setup. First remote API verification uses the native client.
func Run(ctx context.Context, cfg Options) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	certPEM, err := readInput(cfg.ClientCert, false)
	if err != nil {
		return errors.New("cannot read the public Incus operator certificate")
	}
	keyPEM, err := readInput(cfg.ClientKey, true)
	if err != nil {
		return errors.New("cannot read the private Incus operator key")
	}
	defer clear(keyPEM)
	operator, err := parseCertificate(certPEM)
	if err != nil {
		return errors.New("invalid or expired Incus operator certificate")
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return errors.New("the Incus operator certificate and key do not match")
	}
	knownPin, err := readInput(cfg.ServerPin, false)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("cannot read the existing Incus server pin")
	}
	remote, closeRemote, err := connectRig(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeRemote()
	pin, err := prepare(ctx, remote, cfg.Listener, cfg.Name, operator, knownPin)
	if err != nil {
		return err
	}
	client, err := incusapi.Connect(ctx, incusapi.Config{
		Endpoint: cfg.Endpoint, Project: api.ProjectDefaultName,
		ServerCertPEM: string(pin), ClientCertPEM: string(certPEM), ClientKeyPEM: string(keyPEM),
	})
	if err != nil {
		return errors.New("operator HTTPS authentication failed against the pinned Incus server")
	}
	client.Close()
	if len(knownPin) == 0 {
		return publishPin(cfg.ServerPin, pin)
	}
	return nil
}

func prepare(ctx context.Context, local localAPI, listener, name string, operator *x509.Certificate, knownPin []byte) ([]byte, error) {
	var server api.Server
	_, err := local.request(ctx, http.MethodGet, "/1.0", "", nil, &server)
	if err != nil || server.Auth != "trusted" || server.Environment.ServerClustered {
		return nil, errors.New("enrollment requires a trusted local socket on a standalone Incus server")
	}
	pin := []byte(server.Environment.Certificate)
	remoteCert, err := parseCertificate(pin)
	if err != nil {
		return nil, errors.New("the Incus local API did not return a valid server certificate")
	}
	if len(knownPin) != 0 {
		known, err := parseCertificate(knownPin)
		if err != nil || !known.Equal(remoteCert) {
			return nil, errors.New("the authenticated host returned a different Incus server certificate")
		}
	}
	if existing := server.Config["core.https_address"]; existing != "" && existing != listener {
		return nil, errors.New("the existing Incus HTTPS listener differs from the requested listener")
	}
	if err := ensureTrust(ctx, local, name, operator); err != nil {
		return nil, err
	}
	if err := ensureListener(ctx, local, listener); err != nil {
		return nil, err
	}
	return pin, nil
}

func ensureTrust(ctx context.Context, local localAPI, name string, operator *x509.Certificate) error {
	fingerprint := sha256.Sum256(operator.Raw)
	expected := hex.EncodeToString(fingerprint[:])
	trusted := func() (bool, error) {
		var entries []api.Certificate
		_, err := local.request(ctx, http.MethodGet, "/1.0/certificates?recursion=1", "", nil, &entries)
		if err != nil || entries == nil {
			return false, errors.New("cannot read the local Incus trust store")
		}
		var match bool
		for _, entry := range entries {
			if entry.Fingerprint == expected {
				if entry.Restricted || entry.Type != "client" {
					return false, errors.New("operator certificate already has a different Incus authorization")
				}
				match = true
			} else if entry.Name == name {
				return false, errors.New("operator certificate name is already in use")
			}
		}
		return match, nil
	}
	if match, err := trusted(); match || err != nil {
		return err
	}
	payload := api.CertificatesPost{CertificatePut: api.CertificatePut{
		Name: name, Type: "client", Certificate: base64.StdEncoding.EncodeToString(operator.Raw),
	}}
	_, _ = local.request(ctx, http.MethodPost, "/1.0/certificates", "", payload, nil)
	if match, err := trusted(); !match || err != nil {
		return errors.New("could not verify the enrolled operator certificate")
	}
	return nil
}

func ensureListener(ctx context.Context, local localAPI, listener string) error {
	var server api.Server
	etag, err := local.request(ctx, http.MethodGet, "/1.0", "", nil, &server)
	if err != nil {
		return err
	}
	switch server.Config["core.https_address"] {
	case listener:
		return nil
	case "":
		if !incusapi.ExactETag(etag) {
			return errors.New("the HTTPS listener update requires the Incus ETag")
		}
		payload := api.ServerPut{Config: api.ConfigMap{"core.https_address": listener}}
		if _, err := local.request(ctx, http.MethodPatch, "/1.0", etag, payload, nil); err != nil {
			return errors.New("could not set the Incus HTTPS listener with its observed ETag")
		}
	default:
		return errors.New("the Incus HTTPS listener changed during enrollment")
	}
	server = api.Server{}
	if _, err := local.request(ctx, http.MethodGet, "/1.0", "", nil, &server); err != nil ||
		server.Config["core.https_address"] != listener {
		return errors.New("could not verify the configured Incus HTTPS listener")
	}
	return nil
}

func parseCertificate(raw []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" || strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("expected a single PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return nil, errors.New("certificate is outside its validity period")
	}
	return cert, nil
}

func readInput(path string, private bool) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || (private && info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("invalid enrollment input file or permissions")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || (private && opened.Mode().Perm()&0077 != 0) {
		return nil, errors.New("enrollment input changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(file, 64<<10+1))
	if err != nil || len(data) == 0 || len(data) > 64<<10 {
		return nil, errors.New("invalid enrollment input size")
	}
	return data, nil
}

func publishPin(path string, data []byte) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".incus-pin-*")
	if err != nil {
		return errors.New("cannot stage the local Incus server pin")
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	_, writeErr := temp.Write(data)
	if err := errors.Join(writeErr, temp.Sync(), temp.Close()); err != nil {
		return errors.New("cannot persist the local Incus server pin")
	}
	if err := os.Link(temp.Name(), path); err != nil {
		return fmt.Errorf("cannot publish the Incus server pin without replacing an existing file: %w", err)
	}
	return nil
}

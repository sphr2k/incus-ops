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

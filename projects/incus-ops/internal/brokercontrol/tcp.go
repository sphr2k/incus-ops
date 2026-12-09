package brokercontrol

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
)

// PeerPin is the SHA-256 digest of an enrolled peer's leaf certificate DER.
// A CA provides chain validation, not authorization for a deployment or member.
type PeerPin [sha256.Size]byte

func authorizePeers(pins []PeerPin) (func(tls.ConnectionState) error, error) {
	allowed := make(map[PeerPin]bool, len(pins))
	for _, pin := range pins {
		if pin == (PeerPin{}) {
			return nil, errors.New("empty broker control peer pin")
		}
		allowed[pin] = true
	}
	if len(allowed) == 0 {
		return nil, errors.New("broker control requires enrolled peer pins")
	}
	return func(state tls.ConnectionState) error {
		if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 || !allowed[sha256.Sum256(state.PeerCertificates[0].Raw)] {
			return errors.New("broker control peer is not enrolled")
		}
		return nil
	}, nil
}

// NewTCPClient connects only to the enrolled member at an HTTPS origin.
func NewTCPClient(origin string, credentials tls.Certificate, roots *x509.CertPool, pins []PeerPin) (*Client, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("broker control requires an HTTPS origin")
	}
	verify, err := authorizePeers(pins)
	if err != nil {
		return nil, err
	}
	if roots == nil || len(credentials.Certificate) == 0 || credentials.PrivateKey == nil {
		return nil, errors.New("broker control requires a client identity and dedicated roots")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots.Clone(), Certificates: []tls.Certificate{credentials}, VerifyConnection: verify}, TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 10 * time.Second, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second}
	h := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	wire := connect.NewClient(connecthttp.NewTransport(h, origin, connecthttp.WithReadMaxBytes(maxMessageBytes)))
	return &Client{http: h, wire: controlpbconnect.NewBrokerControlClient(wire)}, nil
}

// TCPTLSConfig authenticates the reconciler before any control RPC is served.
// Use a dedicated listener; do not mount the control API on a workload server.
func TCPTLSConfig(credentials tls.Certificate, roots *x509.CertPool, pins []PeerPin) (*tls.Config, error) {
	verify, err := authorizePeers(pins)
	if err != nil {
		return nil, err
	}
	if roots == nil || len(credentials.Certificate) == 0 || credentials.PrivateKey == nil {
		return nil, errors.New("broker control requires a server identity and dedicated roots")
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{credentials}, ClientCAs: roots.Clone(), ClientAuth: tls.RequireAndVerifyClientCert, VerifyConnection: verify}, nil
}

package brokercontrol

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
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

type wireVersionTransport struct {
	base    http.RoundTripper
	version string
}

func (t wireVersionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set(WireVersionHeader, t.version)
	return t.base.RoundTrip(clone)
}

func (t wireVersionTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// NewTCPClient connects only to the enrolled member at an HTTPS origin,
// verifying deployment/member URI SANs and leaf pins.
func NewTCPClient(origin string, scope Scope, credentials tls.Certificate, roots *x509.CertPool, pins []PeerPin) (*Client, error) {
	if !scope.Valid() {
		return nil, errors.New("broker control requires deployment and member enrollment")
	}
	trust, err := NewPeerTrust(ReconcilerIdentity(scope.Deployment), BrokerIdentity(scope.Deployment, scope.Member), credentials, roots, pins)
	if err != nil {
		return nil, err
	}
	return NewTCPClientWithTrust(origin, trust)
}

// NewTCPClientWithTrust connects to an enrolled member using rotatable mTLS
// credentials and peer pins bound to one deployment and member enrollment.
func NewTCPClientWithTrust(origin string, trust *PeerTrust) (*Client, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("broker control requires an HTTPS origin")
	}
	tlsCfg, err := trust.ClientTLSConfig()
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   3 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       30 * time.Second,
	}
	h := &http.Client{
		Transport:     wireVersionTransport{base: transport, version: WireVersion},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	trust.addOnUpdate(h.CloseIdleConnections)
	wire := connect.NewClient(connecthttp.NewTransport(h, origin, connecthttp.WithReadMaxBytes(maxMessageBytes)))
	return &Client{http: h, wire: controlpbconnect.NewBrokerControlClient(wire), scope: trust.Scope(), trust: trust}, nil
}

// TCPTLSConfig authenticates the reconciler before any control RPC is served.
// Use a dedicated listener; do not mount the control API on a workload server.
func TCPTLSConfig(scope Scope, credentials tls.Certificate, roots *x509.CertPool, pins []PeerPin) (*tls.Config, error) {
	if !scope.Valid() {
		return nil, errors.New("broker control requires deployment and member enrollment")
	}
	trust, err := NewPeerTrust(BrokerIdentity(scope.Deployment, scope.Member), ReconcilerIdentity(scope.Deployment), credentials, roots, pins)
	if err != nil {
		return nil, err
	}
	return TCPTLSConfigWithTrust(trust)
}

// TCPTLSConfigWithTrust builds a TLS 1.3 mTLS server config backed by rotatable
// broker credentials and reconciler peer pins.
func TCPTLSConfigWithTrust(trust *PeerTrust) (*tls.Config, error) {
	return trust.ServerTLSConfig()
}

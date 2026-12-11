package controlapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/url"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/sphr2k/incus-ops/internal/controlapi/wire/v1/controlv1connect"
)

// TokenSource returns a bearer token for one request.
type TokenSource func(context.Context) (string, error)

// ClientOptions select the server and the caller's credential.
type ClientOptions struct {
	// URL is the HTTPS origin of the control API.
	URL string
	// Pin is the server's public key pin (hex SHA-256 of the SPKI). Without
	// a pin the server must present a certificate the system trusts.
	Pin string
	// Certificate authenticates the caller with mTLS when set.
	Certificate *tls.Certificate
	// Token authenticates the caller with a bearer JWT when set.
	Token TokenSource
}

type bearerTransport struct {
	base  http.RoundTripper
	token TokenSource
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.token(req.Context())
	if err != nil {
		return nil, err
	}
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+token)
	return t.base.RoundTrip(clone)
}

// ParseOrigin validates an HTTPS control API origin.
func ParseOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("control API URL must be an https:// origin without path")
	}
	return "https://" + u.Host, nil
}

// PinnedTLSConfig verifies only the server's public key pin; the hostname
// selects the route but does not identify the server.
func PinnedTLSConfig(pin string) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec // VerifyConnection enforces the pin.
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || PublicKeyPin(state.PeerCertificates[0]) != pin {
				return errors.New("control API server key does not match the pinned key")
			}
			return nil
		},
	}
}

// HTTPClient builds the HTTP client for the options.
func (o ClientOptions) HTTPClient() (*http.Client, string, error) {
	origin, err := ParseOrigin(o.URL)
	if err != nil {
		return nil, "", err
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if o.Pin != "" {
		pin, ok := NormalizePin(o.Pin)
		if !ok {
			return nil, "", errors.New("server pin must be a SHA-256 public key fingerprint")
		}
		tlsConfig = PinnedTLSConfig(pin)
	}
	if o.Certificate != nil {
		tlsConfig.Certificates = []tls.Certificate{*o.Certificate}
	}
	var transport http.RoundTripper = &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 3 * time.Minute,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       30 * time.Second,
	}
	if o.Token != nil {
		transport = bearerTransport{base: transport, token: o.Token}
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, origin, nil
}

// NewClient returns a typed ControlService client.
func NewClient(o ClientOptions) (controlv1connect.ControlServiceClient, error) {
	h, origin, err := o.HTTPClient()
	if err != nil {
		return nil, err
	}
	return controlv1connect.NewControlServiceClient(connect.NewClient(
		connecthttp.NewTransport(h, origin, connecthttp.WithReadMaxBytes(maxResponseBytes)))), nil
}

// FetchServerCertificate returns the certificate a server presents, without
// trusting it, so a caller can show and pin its key.
func FetchServerCertificate(ctx context.Context, rawURL string) (*x509.Certificate, error) {
	origin, err := ParseOrigin(rawURL)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(origin)
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: &tls.Config{
		MinVersion: tls.VersionTLS12, ServerName: u.Hostname(),
		InsecureSkipVerify: true, //nolint:gosec // The caller pins the returned key explicitly.
	}}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, errors.New("server presented no certificate")
	}
	return certs[0], nil
}

// DiscoverDeviceLogin calls the API without credentials and reads the OIDC
// login the server advertises on its Unauthenticated answer.
func DiscoverDeviceLogin(ctx context.Context, o ClientOptions) (DeviceLogin, error) {
	o.Token, o.Certificate = nil, nil
	h, origin, err := o.HTTPClient()
	if err != nil {
		return DeviceLogin{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+controlv1connect.ControlServiceGetStatusProcedure, http.NoBody)
	if err != nil {
		return DeviceLogin{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.Do(req)
	if err != nil {
		return DeviceLogin{}, err
	}
	_ = resp.Body.Close()
	login := DeviceLogin{
		Issuer:   resp.Header.Get("X-IncusOps-OIDC-Issuer"),
		ClientID: resp.Header.Get("X-IncusOps-OIDC-ClientID"),
		Audience: resp.Header.Get("X-IncusOps-OIDC-Audience"),
	}
	if resp.StatusCode != http.StatusUnauthorized || login.Issuer == "" || login.ClientID == "" {
		return DeviceLogin{}, errors.New("server advertises no OIDC device login")
	}
	return login, nil
}

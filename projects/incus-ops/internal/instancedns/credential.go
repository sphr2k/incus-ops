package instancedns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

var ErrCredentialUnavailable = errors.New("DNS credential unavailable")

// BrokerToken requests only the management credential bound to the policy revision.
func BrokerToken(ctx context.Context, controlDir string, request policy.DNSCredentialRequest) (string, error) {
	if !filepath.IsAbs(controlDir) || !request.Revision.Valid() {
		return "", ErrCredentialUnavailable
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return "", ErrCredentialUnavailable
	}
	socket := filepath.Join(controlDir, policy.DNSCredentialSocket)
	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socket)
		},
		DisableKeepAlives: true,
	}
	client := &http.Client{Transport: transport, Timeout: 12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://broker"+policy.DNSCredentialPath, bytes.NewReader(raw))
	if err != nil {
		return "", ErrCredentialUnavailable
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", ErrCredentialUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", ErrCredentialUnavailable
	}
	token, err := io.ReadAll(io.LimitReader(resp.Body, policy.DNSCredentialMaxBytes+1))
	defer clear(token)
	if err != nil || len(token) == 0 || len(token) > policy.DNSCredentialMaxBytes ||
		strings.ContainsFunc(string(token), func(r rune) bool { return r < '!' || r > '~' }) {
		return "", ErrCredentialUnavailable
	}
	return string(token), nil
}

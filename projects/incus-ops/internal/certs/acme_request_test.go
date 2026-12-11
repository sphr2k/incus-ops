package certs

import (
	"crypto/x509"
	"net"
	"net/url"
	"testing"
	"time"
)

// The ACME manager signs nothing it cannot obtain from a public CA: a request
// carrying fields only the internal issuer honours fails before any order.
func TestACMEManagerRejectsInternalIssuerOnlyFields(t *testing.T) {
	m, err := NewManager(Config{StorageDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	base := EnsureRequest{Name: "edge", DNSNames: []string{"edge.example.test"}, DNSProvider: &memoryDNS01{}}
	for name, mutate := range map[string]func(*EnsureRequest){
		"ip address":   func(r *EnsureRequest) { r.IPAddresses = []net.IP{net.IPv4(192, 0, 2, 1)} },
		"uri":          func(r *EnsureRequest) { r.URIs = []*url.URL{{Scheme: "incus-ops", Host: "control"}} },
		"usage":        func(r *EnsureRequest) { r.Usages = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} },
		"lifetime":     func(r *EnsureRequest) { r.Lifetime = time.Hour },
		"renew before": func(r *EnsureRequest) { r.RenewBefore = time.Hour },
	} {
		t.Run(name, func(t *testing.T) {
			req := base
			mutate(&req)
			if req.ACMECompatible() {
				t.Fatal("request reported as ACME compatible")
			}
			if _, err := m.Ensure(t.Context(), req); err == nil {
				t.Fatal("ACME manager accepted an internal-only request")
			}
		})
	}
	if !base.ACMECompatible() {
		t.Fatal("a DNS-only request must stay ACME compatible")
	}
}

//go:build linux || darwin

package broker

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestTCPControlPublishesLocalWorkloadSocket(t *testing.T) {
	issue := func(serial int64, usage x509.ExtKeyUsage) (*x509.Certificate, tls.Certificate) {
		t.Helper()
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		cert := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
		der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return parsed, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}
	}
	serverCert, serverIdentity := issue(1, x509.ExtKeyUsageServerAuth)
	clientCert, clientIdentity := issue(2, x509.ExtKeyUsageClientAuth)
	trustClient, trustServer := x509.NewCertPool(), x509.NewCertPool()
	trustClient.AddCert(clientCert)
	trustServer.AddCert(serverCert)
	serverTLS, err := brokercontrol.TCPTLSConfig(serverIdentity, trustClient, []brokercontrol.PeerPin{sha256.Sum256(clientCert.Raw)})
	if err != nil {
		t.Fatal(err)
	}
	cfg := rpcControlFixture(t)
	s := openBroker(t, cfg, providerFunc(func(context.Context, []string) (map[string]string, error) {
		return map[string]string{"ALPHA": "synthetic-private"}, nil
	}))
	t.Cleanup(s.close)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := s.serveControl(t.Context(), brokercontrol.NewStatusHub(s.session), tls.NewListener(listener, serverTLS), func() {})
	t.Cleanup(stop)
	client, err := brokercontrol.NewTCPClient("https://"+listener.Addr().String(), clientIdentity, trustServer, []brokercontrol.PeerPin{sha256.Sum256(serverCert.Raw)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	record := testRecord(bindingA, "alpha")
	data, rev := rpcBundle(t, cfg, 1, record)
	if err := client.ApplyPolicy(t.Context(), data, rev); err != nil {
		t.Fatal(err)
	}
	status, err := client.GetStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ack, err := brokercontrol.Ack(status, rev, time.Now(), time.Minute)
	if err != nil || ack.Confirm(rev, record.ID, time.Now(), time.Minute) != nil {
		t.Fatalf("binding not ready: %v", err)
	}
	info, err := os.Lstat(filepath.Join(cfg.SocketDir, record.ID, policy.SocketFile))
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("workload socket not published: %v", err)
	}
	if code, got := resolveUnix(t, cfg.SocketDir, record.ID); code != http.StatusOK || got.Generation != rev.Generation || got.Env["VALUE"] != "synthetic-private" {
		t.Fatal("workload did not resolve its authorized fixture value")
	}
	data, next := rpcBundle(t, cfg, 2)
	if err := client.ApplyPolicy(t.Context(), data, next); err != nil {
		t.Fatal(err)
	}
	status, err = client.GetStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ack, err = brokercontrol.Ack(status, next, time.Now(), time.Minute)
	if err != nil || len(ack.Ready) != 0 {
		t.Fatalf("revocation not acknowledged: %v", err)
	}
	response, err := policyUnixClient(t, cfg.SocketDir, record.ID).Get("http://unix/v1/resolve")
	if response != nil {
		_ = response.Body.Close()
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("revoked workload socket remained reachable: %v", err)
	}

}

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"flag"
	"io"
	"math/big"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestTCPControlFlagsFailClosed(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"-control-listen", "127.0.0.1:1234"},
		{"-control-deployment", uuid.NewString()},
		{"-control-member", uuid.NewString()},
		{"-control-reconciler-pin", strings.Repeat("a", 66)},
		{"-control-reconciler-pin", strings.Repeat("0", 64)},
		{"-control-reconciler-pin", strings.Repeat("a", 64)},
	} {
		var cfg tcpControlFlags
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		cfg.register(fs)
		err := fs.Parse(args)
		if err != nil {
			if len(args) == 0 {
				t.Fatal(err)
			}
			continue
		}
		got, err := cfg.config()
		if got != nil || (err != nil) != (len(args) > 0) {
			t.Fatalf("unexpected result for %q: %v", args, err)
		}
	}
}

type readyTestHandler struct {
	controlpbconnect.UnimplementedBrokerControlHandler
	hub *brokercontrol.StatusHub
}

func (h readyTestHandler) GetStatus(ctx context.Context, req *pb.StatusRequest) (*pb.BrokerStatus, error) {
	return h.hub.GetStatus(ctx, req)
}

func writeTestKeyPair(t *testing.T, dir, prefix string, parent *x509.Certificate, signer ed25519.PrivateKey, serial int64, id brokercontrol.PeerIdentity) (certPath, keyPath string, cert *x509.Certificate, pair tls.Certificate, key ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	if parent == nil {
		tmpl.IsCA = true
		tmpl.KeyUsage |= x509.KeyUsageCertSign
		parent, signer = tmpl, priv
	} else {
		uri, err := id.URI()
		if err != nil {
			t.Fatal(err)
		}
		usage := x509.ExtKeyUsageServerAuth
		if id.Role == brokercontrol.RoleReconciler {
			usage = x509.ExtKeyUsageClientAuth
		}
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{usage}
		tmpl.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
		tmpl.URIs = []*url.URL{uri}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, prefix+".crt")
	keyPath = filepath.Join(dir, prefix+".key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath, parsed, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: parsed}, priv
}

func TestRunBrokerReadyOverTCPmTLS(t *testing.T) {
	dir := t.TempDir()
	deployment, member, epoch, session := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scope := brokercontrol.Scope{Deployment: deployment, Member: member}

	caPath, _, caCert, _, caKey := writeTestKeyPair(t, dir, "ca", nil, nil, 1, brokercontrol.PeerIdentity{})
	_, _, brokerCert, brokerPair, _ := writeTestKeyPair(t, dir, "broker", caCert, caKey, 2, brokercontrol.BrokerIdentity(deployment, member))
	recCertPath, recKeyPath, recCert, _, _ := writeTestKeyPair(t, dir, "reconciler", caCert, caKey, 3, brokercontrol.ReconcilerIdentity(deployment))

	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	hub := brokercontrol.NewScopedStatusHub(session, scope)
	rev := policy.Revision{Epoch: epoch, Generation: 1, Hash: strings.Repeat("b", 64)}
	now := time.Now()
	hub.Publish(session, rev, policy.Ack{Version: policy.Version, Revision: rev, Ready: []string{}, RefreshedAt: now}, policy.RefreshReport{}, nil, now)

	srv := httptest.NewUnstartedServer(brokercontrol.TCPHandler(readyTestHandler{hub: hub}))
	var err error
	srv.TLS, err = brokercontrol.TCPTLSConfig(scope, brokerPair, roots, []brokercontrol.PeerPin{sha256.Sum256(recCert.Raw)})
	if err != nil {
		t.Fatal(err)
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	brokerPin := sha256.Sum256(brokerCert.Raw)
	baseArgs := []string{
		"-control-url", srv.URL,
		"-control-deployment", deployment.String(),
		"-control-member", member.String(),
		"-control-tls-cert", recCertPath,
		"-control-tls-key", recKeyPath,
		"-control-server-ca", caPath,
		"-control-broker-pin", hex.EncodeToString(brokerPin[:]),
		"-epoch", epoch.String(),
	}
	if code := runBrokerReady(baseArgs, io.Discard); code != 0 {
		t.Fatalf("expected broker ready over TCP/mTLS to succeed, got exit %d", code)
	}
	// Mixing Unix control-dir with TCP mTLS fails closed.
	if code := runBrokerReady(append([]string{"-control-dir", dir}, baseArgs...), io.Discard); code != 2 {
		t.Fatalf("expected exit 2 when mixing -control-dir and TCP flags, got %d", code)
	}
	// Wrong epoch fails closed.
	wrongEpoch := append([]string(nil), baseArgs...)
	wrongEpoch[len(wrongEpoch)-1] = uuid.NewString()
	if code := runBrokerReady(wrongEpoch, io.Discard); code != 1 {
		t.Fatalf("expected exit 1 for wrong epoch, got %d", code)
	}
	// Wrong member fails closed.
	wrongMember := append([]string(nil), baseArgs...)
	wrongMember[5] = uuid.NewString()
	if code := runBrokerReady(wrongMember, io.Discard); code != 1 {
		t.Fatalf("expected exit 1 for wrong member, got %d", code)
	}
}

func TestSelfSignedBrokerFlagsCreateTheKeyOncePublishTheCertificateAndLoadThePins(t *testing.T) {
	dir := t.TempDir()
	deployment, member := uuid.New(), uuid.New()
	key, cert, pins := filepath.Join(dir, "state", "key.pem"), filepath.Join(dir, "exchange", "cert.pem"), filepath.Join(dir, "exchange", "pins")
	for _, d := range []string{filepath.Dir(key), filepath.Dir(cert)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"-control-listen", "127.0.0.1:7443", "-control-deployment", deployment.String(), "-control-member", member.String(),
		"-control-self-signed-key", key, "-control-self-signed-cert", cert, "-control-reconciler-pins", pins}
	load := func(args []string) error {
		var f tcpControlFlags
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		f.register(fs)
		if err := fs.Parse(args); err != nil {
			return err
		}
		_, err := f.config()
		return err
	}
	// The reconciler writes its pin before the broker's first start.
	if err := load(args); err == nil {
		t.Fatal("a broker started without the reconciler's pin file")
	}
	reconcilerPin := brokercontrol.PeerPin{9}
	if err := os.WriteFile(pins, brokercontrol.EncodePins([]brokercontrol.PeerPin{reconcilerPin}), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := load(args); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(cert)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(key); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("broker key: %v, %v", info, err)
	}
	keyBytes, _ := os.ReadFile(key)
	if strings.Contains(string(first), string(keyBytes)) {
		t.Fatal("the published certificate holds the key")
	}
	pin, err := brokercontrol.PinnedCertificate(brokercontrol.BrokerIdentity(deployment, member), first)
	if err != nil {
		t.Fatal(err)
	}
	// A restart keeps the key and so the certificate and its pin.
	if err := load(args); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(cert)
	if again2, _ := brokercontrol.PinnedCertificate(brokercontrol.BrokerIdentity(deployment, member), again); again2 != pin {
		t.Fatal("a restart changed the broker's pin")
	}
	// CA-based flags never mix with the self-signed identity.
	if err := load(append(args, "-control-reconciler-pin", hex.EncodeToString(reconcilerPin[:]))); err == nil {
		t.Fatal("self-signed and CA-based control flags were mixed")
	}
}

func TestBrokerReadyUsesRetainedReconcilerIdentityForPinnedControl(t *testing.T) {
	deployment, member, epoch, session := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scope := brokercontrol.Scope{Deployment: deployment, Member: member}
	local, remote := brokercontrol.ReconcilerIdentity(deployment), brokercontrol.BrokerIdentity(deployment, member)
	keyPath := filepath.Join(t.TempDir(), "reconciler.key")
	key, err := brokercontrol.LoadOrCreateControlKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	reconciler, _, err := brokercontrol.SelfSignedIdentity(local, key)
	if err != nil {
		t.Fatal(err)
	}
	_, brokerKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	broker, _, err := brokercontrol.SelfSignedIdentity(remote, brokerKey)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := brokercontrol.NewPinnedPeerTrust(remote, local, broker,
		[]brokercontrol.PeerPin{brokercontrol.PinOf(reconciler.Certificate[0])})
	if err != nil {
		t.Fatal(err)
	}
	hub := brokercontrol.NewScopedStatusHub(session, scope)
	rev := policy.Revision{Epoch: epoch, Generation: 1, Hash: strings.Repeat("b", 64)}
	now := time.Now()
	hub.Publish(session, rev, policy.Ack{Version: policy.Version, Revision: rev, Ready: []string{}, RefreshedAt: now}, policy.RefreshReport{}, nil, now)

	server := httptest.NewUnstartedServer(brokercontrol.TCPHandler(readyTestHandler{hub: hub}))
	server.TLS, err = brokercontrol.TCPTLSConfigWithTrust(trust)
	if err != nil {
		t.Fatal(err)
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	args := []string{
		"-control-url", server.URL,
		"-control-deployment", deployment.String(),
		"-control-member", member.String(),
		"-control-self-signed-key", keyPath,
		"-epoch", epoch.String(),
	}
	pin := brokercontrol.PinOf(broker.Certificate[0])
	if code := runBrokerReady(append(args, "-control-broker-pin", hex.EncodeToString(pin[:])), io.Discard); code != 0 {
		t.Fatalf("readiness with retained identity returned %d", code)
	}
	if code := runBrokerReady(append(args, "-control-broker-pin", strings.Repeat("a", 64)), io.Discard); code != 1 {
		t.Fatalf("readiness with wrong broker pin returned %d", code)
	}
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	if code := runBrokerReady(append(args, "-control-broker-pin", hex.EncodeToString(pin[:])), io.Discard); code != 2 {
		t.Fatalf("readiness without retained identity returned %d", code)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("readiness unexpectedly wrote a control key: %v", err)
	}
}

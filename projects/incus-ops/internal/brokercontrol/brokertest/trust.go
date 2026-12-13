// Package brokertest supplies synthetic identities for tests of the pinned
// broker control connection.
package brokertest

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"testing"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
)

func PinnedTrust(t testing.TB, scope brokercontrol.Scope) (server, client *brokercontrol.PeerTrust) {
	t.Helper()
	broker := brokercontrol.BrokerIdentity(scope.Deployment, scope.Member)
	reconciler := brokercontrol.ReconcilerIdentity(scope.Deployment)
	serverCert, clientCert := certificate(t, broker), certificate(t, reconciler)
	server, err := brokercontrol.NewPinnedPeerTrust(broker, reconciler, serverCert,
		[]brokercontrol.PeerPin{brokercontrol.PinOf(clientCert.Certificate[0])})
	if err != nil {
		t.Fatal(err)
	}
	client, err = brokercontrol.NewPinnedPeerTrust(reconciler, broker, clientCert,
		[]brokercontrol.PeerPin{brokercontrol.PinOf(serverCert.Certificate[0])})
	if err != nil {
		t.Fatal(err)
	}
	return server, client
}

func certificate(t testing.TB, id brokercontrol.PeerIdentity) tls.Certificate {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert, _, err := brokercontrol.SelfSignedIdentity(id, key)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

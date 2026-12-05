//go:build linux || darwin

package broker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/instancedns"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestDNSCredentialSocketRevisionAndRotation(t *testing.T) {
	t.Run("legacy", func(t *testing.T) { testDNSCredentialSocket(t, false) })
	t.Run("rpc", func(t *testing.T) { testDNSCredentialSocket(t, true) })
}

func testDNSCredentialSocket(t *testing.T, rpc bool) {
	t.Helper()
	cfg, publisher := brokerFixture(t)
	cfg.CredentialsDir = t.TempDir()
	source := policy.LocalSource{Volume: "ops-fixture", Directory: "private", UID: uint32(os.Geteuid()), GID: uint32(os.Getegid())}
	directory := filepath.Join(cfg.CredentialsDir, source.Volume, source.Directory)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	storeToken := func(token string) {
		t.Helper()
		pending := filepath.Join(directory, "pending")
		if err := os.WriteFile(pending, []byte(token), 0o400); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(pending, filepath.Join(directory, "token")); err != nil {
			t.Fatal(err)
		}
	}
	zone := strings.Repeat("a", 32)
	grant := policy.DNSGrant{ZoneID: zone, Token: policy.Projection{Key: "token", Source: policy.ProviderSource{LocalFile: &source}}}
	credentialDir := cfg.AckDir
	if rpc {
		cfg.ControlDir = filepath.Join(filepath.Dir(cfg.SocketDir), "c")
		if err := os.Mkdir(cfg.ControlDir, 0o750); err != nil {
			t.Fatal(err)
		}
		cfg.PolicyDir, cfg.AckDir = "", ""
		credentialDir = cfg.ControlDir
	}
	s := openBroker(t, cfg, nil)
	defer s.close()
	var client *brokercontrol.Client
	if rpc {
		closeControl, err := s.startControl(t.Context(), cfg, brokercontrol.NewStatusHub(s.session))
		if err != nil {
			t.Fatal(err)
		}
		defer closeControl()
		client, err = brokercontrol.NewClient(filepath.Join(cfg.ControlDir, brokercontrol.SocketName))
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
	}
	publishDNS := func(generation uint64, dns map[string]policy.DNSGrant) policy.Revision {
		t.Helper()
		data, rev, err := (policy.Bundle{Version: policy.Version, Epoch: cfg.Epoch, Generation: generation, Bindings: []policy.Binding{}, DNS: dns}).Encode()
		if err != nil {
			t.Fatal(err)
		}
		if rpc {
			err = client.ApplyPolicy(t.Context(), data, rev)
		} else {
			err = policy.WriteFile(publisher, policy.BundleFile, data, 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	rev := publishDNS(1, map[string]policy.DNSGrant{"public": grant})
	if !rpc {
		checkReload(t, s)
	}
	request := policy.DNSCredentialRequest{Revision: rev, Provider: "public", ZoneID: zone}
	if _, err := instancedns.BrokerToken(t.Context(), credentialDir, request); err == nil {
		t.Fatal("resolved missing token")
	}
	for _, expected := range []string{"fixture-one", "fixture-two"} {
		storeToken(expected)
		got, err := instancedns.BrokerToken(t.Context(), credentialDir, request)
		if err != nil || got != expected {
			t.Fatalf("token did not resolve: %v", err)
		}
	}
	request.ZoneID = strings.Repeat("b", 32)
	if _, err := instancedns.BrokerToken(t.Context(), credentialDir, request); err == nil {
		t.Fatal("resolved token for another zone")
	}
	request.ZoneID = zone
	publishDNS(2, nil)
	if _, err := instancedns.BrokerToken(t.Context(), credentialDir, request); err == nil {
		t.Fatal("resolved token for a stale revision")
	}
}

package observer

import (
	"context"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/incusapi"
)

func TestRuntimeAddressesOnIncus(t *testing.T) {
	dir := os.Getenv("INCUS_VOLUME_FIXTURE_TLS")
	if dir == "" {
		t.Skip("requires the disposable pinned Incus CI fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	run := func(args ...string) {
		t.Helper()
		output, err := exec.CommandContext(ctx, "sudo", append([]string{"incus"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("Incus fixture command %v failed: %v\n%s", args, err, output)
		}
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	run("network", "create", "observer-fixture", "ipv4.address=none", "ipv6.address=none")
	run("profile", "create", "observer-nic-fixture")
	run("profile", "device", "add", "observer-nic-fixture", "profile-nic", "nic", "network=observer-fixture", "name=eth1")
	netClient, err := incusapi.Connect(ctx, incusapi.Config{
		Endpoint: "https://127.0.0.1:8443", Project: "default",
		ServerCertPEM: read("server.crt"), ClientCertPEM: read("client.crt"), ClientKeyPEM: read("client.key"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer netClient.Close()
	st := state.WrapCore(inmem.NewState())
	engine, err := cosi.NewRuntime(st, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	const refresh = time.Second
	observer, err := New(netClient, Options{NetworkRefreshInterval: refresh})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.RegisterController(observer); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- engine.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("observer runtime: %v", err)
		}
	}()

	const workload = "observer-address-fixture"
	scope := Scope{Project: "default", Kind: InstanceType}
	key := Key{scope, workload}
	await(t, func() bool { return coverageOf(t, st, scope).Complete })
	run("launch", "images:alpine/3.22", workload, "-p", "default", "-p", "observer-nic-fixture")
	run("exec", workload, "--", "ip", "link", "set", "eth1", "up")
	run("exec", workload, "--", "ip", "addr", "add", "192.0.2.10/24", "dev", "eth1")
	current := func() (InstanceSpec, bool) {
		item, err := st.Get(ctx, key.Pointer())
		if state.IsNotFoundError(err) {
			return InstanceSpec{}, false
		}
		if err != nil {
			t.Fatal(err)
		}
		return *item.(*ObservedInstance).TypedSpec(), true
	}
	hasAddress := func(expected string) bool {
		instance, ok := current()
		if !ok || instance.Network.State != NetworkKnown {
			return false
		}
		for _, nic := range instance.Network.Attachments {
			if nic.Device != "profile-nic" || nic.Mapping != MappingResolved ||
				nic.Network != "observer-fixture" || nic.Project != "default" || nic.Interface != "eth1" {
				continue
			}
			for _, addr := range nic.Addresses {
				if addr.Prefix == netip.MustParsePrefix(expected) {
					return true
				}
			}
		}
		return false
	}
	await(t, func() bool { return hasAddress("192.0.2.10/24") })
	before, _ := current()
	run("exec", workload, "--", "ip", "addr", "flush", "dev", "eth1", "scope", "global")
	run("exec", workload, "--", "ip", "addr", "add", "192.0.2.11/24", "dev", "eth1")
	started := time.Now()
	await(t, func() bool { return hasAddress("192.0.2.11/24") && !hasAddress("192.0.2.10/24") })
	after, _ := current()
	if after.Digest != before.Digest {
		t.Fatal("address-only changes altered the configuration digest")
	}
	t.Logf("profile-inherited NIC address changed in %s (refresh interval %s)", time.Since(started), refresh)
	run("stop", workload, "--force")
	await(t, func() bool {
		instance, present := current()
		return present && instance.Network.State == NetworkNotRunning
	})
	run("delete", workload)
	await(t, func() bool {
		_, present := current()
		return !present
	})
}

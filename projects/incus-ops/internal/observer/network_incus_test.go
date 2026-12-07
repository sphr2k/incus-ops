package observer

import (
	"context"
	"net/http/httptrace"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	t.Run("container", func(t *testing.T) {
		testRuntimeAddressesOnIncus(t, dir, "images:alpine/3.22", false)
	})
	t.Run("vm", func(t *testing.T) {
		if _, err := os.Stat("/dev/kvm"); os.IsNotExist(err) {
			t.Skip("the pinned native CI runner has no /dev/kvm")
		} else if err != nil {
			t.Fatal(err)
		}
		testRuntimeAddressesOnIncus(t, dir, "images:debian/13", true)
	})
}

func testRuntimeAddressesOnIncus(t *testing.T, dir, image string, vm bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	run := func(args ...string) string {
		t.Helper()
		output, err := exec.CommandContext(ctx, "sudo", append([]string{"incus"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("Incus fixture command %v failed: %v\n%s", args, err, output)
		}
		return string(output)
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	const network = "obs-fixture"
	const profile = "observer-nic-fixture"
	run("network", "create", network, "ipv4.address=none", "ipv6.address=none")
	defer run("network", "delete", network)
	run("profile", "create", profile)
	defer run("profile", "delete", profile)
	device := []string{"profile", "device", "add", profile, "profile-nic", "nic", "network=" + network}
	if !vm {
		device = append(device, "name=eth1")
	}
	run(device...)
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
	engineCtx, stopEngine := context.WithCancel(ctx)
	go func() { stopped <- engine.Run(engineCtx) }()
	defer func() {
		stopEngine()
		if err := <-stopped; err != nil {
			t.Errorf("observer runtime: %v", err)
		}
	}()

	const workload = "observer-address-fixture"
	scope := Scope{Project: "default", Kind: InstanceType}
	key := Key{scope, workload}
	await(t, func() bool { return coverageOf(t, st, scope).Complete })
	launch := []string{"launch", image, workload, "-p", "default", "-p", profile}
	if vm {
		launch = append(launch, "--vm")
	}
	run(launch...)
	deleted := false
	defer func() {
		if !deleted {
			run("delete", workload, "--force")
		}
	}()
	readiness, stopWaiting := context.WithTimeout(ctx, 2*time.Minute)
	defer stopWaiting()
	for {
		output, err := exec.CommandContext(readiness, "sudo", "incus", "exec", workload, "--", "true").CombinedOutput()
		if err == nil {
			break
		}
		select {
		case <-readiness.Done():
			t.Fatalf("guest did not become ready: %v\n%s", err, output)
		case <-time.After(time.Second):
		}
	}

	mac := strings.TrimSpace(run("config", "get", workload, "volatile.profile-nic.hwaddr"))
	// BusyBox ip has no JSON output. Both guests expose their NICs in sysfs.
	iface := strings.TrimSpace(run("exec", workload, "--", "sh", "-c", `
        for address in /sys/class/net/*/address; do
            if [ "$(cat "$address")" = "$1" ]; then
                device=${address%/address}
                printf '%s\n' "${device##*/}"
            fi
        done
    `, "sh", mac))
	if iface == "" || strings.Contains(iface, "\n") {
		t.Fatalf("expected one guest interface for inherited NIC with MAC %q, got %q", mac, iface)
	}
	run("exec", workload, "--", "ip", "link", "set", iface, "up")
	run("exec", workload, "--", "ip", "addr", "add", "192.0.2.10/24", "dev", iface)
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
	defer func() {
		if t.Failed() && !deleted {
			observed, present := current()
			t.Logf("last COSI observation (present=%t): %+v", present, observed.Network)
		}
	}()
	hasAddress := func(expected string) bool {
		instance, ok := current()
		if !ok || instance.Network.State != NetworkKnown {
			return false
		}
		for _, nic := range instance.Network.Attachments {
			if nic.Device != "profile-nic" || nic.Mapping != MappingResolved ||
				nic.Network != "obs-fixture" || nic.Project != "default" || nic.Interface != iface {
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
	run("exec", workload, "--", "ip", "addr", "flush", "dev", iface, "scope", "global")
	run("exec", workload, "--", "ip", "addr", "add", "192.0.2.11/24", "dev", iface)
	started := time.Now()
	await(t, func() bool { return hasAddress("192.0.2.11/24") && !hasAddress("192.0.2.10/24") })
	after, _ := current()
	if after.Digest != before.Digest {
		t.Fatal("address-only changes altered the configuration digest")
	}
	t.Logf("profile-inherited NIC address changed in %s (refresh interval %s)", time.Since(started), refresh)
	// Trace an actual refresh in isolation from the controller's ongoing polls.
	var requests atomic.Int64
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { requests.Add(1) },
	})
	results := make(chan networkResult)
	go observer.readNetworks(traced, results)
	samples := 0
	observed := false
	for result := range results {
		if result.failed {
			t.Error("traced network refresh failed")
			continue
		}
		samples++
		if result.key == key && result.network.State == NetworkKnown {
			observed = true
		}
	}
	if !observed {
		t.Error("traced network refresh did not observe the running fixture")
	}
	if got, want := requests.Load(), int64(1+samples); got != want {
		t.Errorf("network refresh issued %d HTTP requests, expected %d for inventory and running-instance state", got, want)
	}
	t.Logf("network refresh issued %d HTTP requests for %d running instances (refresh interval %s)", requests.Load(), samples, refresh)

	run("stop", workload, "--force")
	await(t, func() bool {
		instance, present := current()
		return present && instance.Network.State == NetworkNotRunning
	})
	run("delete", workload)
	deleted = true
	await(t, func() bool {
		_, present := current()
		return !present
	})
}

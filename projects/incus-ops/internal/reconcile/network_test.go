package reconcile

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func TestExistingInstanceNetworkRequiresExplicitMigration(t *testing.T) {
	devices := api.DevicesMap{
		"eth0": {"type": "nic", "network": "services", "ipv4.address": "10.1.2.3", "ipv6.address": "fd00::3"},
	}
	live := &api.Instance{ExpandedDevices: devices, InstancePut: api.InstancePut{Devices: devices}}
	owned := []ownership.Field{{Kind: ownership.Device, Name: "eth0"}}
	desired := manifest.InstanceSpec{
		PowerState:  "Running",
		NetworkRef:  &manifest.NetworkReference{Kind: manifest.NetworkKind, Name: "services"},
		IPv4Address: "10.1.2.3",
		IPv6Address: "fd00::3",
	}
	if err := checkNetworkChange(live, desired, owned, false); err != nil {
		t.Fatal(err)
	}
	allowTrue := true
	allowFalse := false
	changes := []manifest.InstanceSpec{
		{PowerState: "Running", NetworkRef: &manifest.NetworkReference{Kind: manifest.NetworkKind, Name: "other"}},
		{PowerState: "Running", NetworkRef: desired.NetworkRef, IPv4Address: "10.1.2.4", IPv6Address: "fd00::3"},
		{PowerState: "Running", NetworkRef: desired.NetworkRef, IPv4Address: "10.1.2.3", IPv6Address: "fd00::4"},
		{PowerState: "Running"},
	}
	for _, change := range changes {
		// Unset allowRestart -> rejected even with allowPower.
		if err := checkNetworkChange(live, change, owned, true); !errors.Is(err, ErrNetworkChange) {
			t.Fatalf("network change with unset allowRestart was admitted: %v", err)
		}
		// allowRestart: false -> rejected even with allowPower.
		denied := change
		denied.AllowRestart = &allowFalse
		if err := checkNetworkChange(live, denied, owned, true); !errors.Is(err, ErrNetworkChange) {
			t.Fatalf("network change with allowRestart=false was admitted: %v", err)
		}
		// allowRestart: true, allowPower: false -> rejected.
		allowed := change
		allowed.AllowRestart = &allowTrue
		if err := checkNetworkChange(live, allowed, owned, false); !errors.Is(err, ErrNetworkChange) {
			t.Fatalf("network change with allowPower=false was admitted: %v", err)
		}
		// allowRestart: true, allowPower: true, PowerState: Unmanaged -> rejected.
		unmanaged := allowed
		unmanaged.PowerState = "Unmanaged"
		if err := checkNetworkChange(live, unmanaged, owned, true); !errors.Is(err, ErrNetworkChange) {
			t.Fatalf("network change with powerState=Unmanaged was admitted: %v", err)
		}
		// allowRestart: true, allowPower: true, PowerState: Running -> admitted.
		if err := checkNetworkChange(live, allowed, owned, true); err != nil {
			t.Fatalf("network change with allowRestart=true and allowPower=true was rejected: %v", err)
		}
	}
}

func TestInstanceNetworkChangeTriggersStopUpdateStart(t *testing.T) {
	a, f, _, rev, _ := testApplier(t)
	ctx := t.Context()

	var events []string
	f.change(func(s *fixture) {
		s.beforeMutation = func(r *http.Request) {
			if s.workload != nil {
				s.workload.ExpandedDevices = s.workload.Devices
			}
			switch r.URL.Path {
			case "/1.0/instances/" + name:
				if r.Method == http.MethodPut {
					events = append(events, "update")
				}
			}
		}
		s.afterPower = func(*http.Request) {
			if s.workload.StatusCode == api.Stopped {
				events = append(events, "stop")
			} else {
				events = append(events, "start")
			}
		}
	})

	desired := desiredInstance()
	restartOnCrash := false
	desired.Spec.RestartOnCrash = &restartOnCrash
	desired.Spec.NetworkRef = &manifest.NetworkReference{Kind: manifest.NetworkKind, Name: "services"}
	desired.Spec.IPv4Address = "10.1.2.3"
	desired.Spec.IPv6Address = "fd00::3"
	desired.Spec.Incus = desired.Spec.WithNetwork()

	if err := a.Instance(ctx, desired, rev); err != nil {
		t.Fatal(err)
	}
	// Mirror Incus ExpandedDevices after creation.
	f.change(func(s *fixture) {
		s.workload.ExpandedDevices = s.workload.Devices
		events = nil
	})

	// Update networkRef, IPv4, and IPv6.
	updated := desired
	updated.Spec.NetworkRef = &manifest.NetworkReference{Kind: manifest.NetworkKind, Name: "other"}
	updated.Spec.IPv4Address = "10.2.3.4"
	updated.Spec.IPv6Address = "fd00::4"
	updated.Spec.Incus = updated.Spec.WithNetwork()

	// 1. Rejected when allowRestart is unset.
	if err := a.Instance(ctx, updated, rev); !errors.Is(err, ErrNetworkChange) {
		t.Fatalf("unset allowRestart: got %v, want ErrNetworkChange", err)
	}
	// 2. Rejected when allowRestart is false.
	allowFalse := false
	updated.Spec.AllowRestart = &allowFalse
	if err := a.Instance(ctx, updated, rev); !errors.Is(err, ErrNetworkChange) {
		t.Fatalf("allowRestart=false: got %v, want ErrNetworkChange", err)
	}
	// 3. Rejected when AllowPower is disabled (even with allowRestart=true).
	allowTrue := true
	updated.Spec.AllowRestart = &allowTrue
	a.options.AllowPower = false
	if err := a.Instance(ctx, updated, rev); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("allowPower=false (Running): got %v, want ErrUnsupported", err)
	}
	// 4. Rejected when PowerState is Unmanaged (even with allowRestart=true + AllowPower=true).
	a.options.AllowPower = true
	unmanaged := updated
	unmanaged.Spec.PowerState = "Unmanaged"
	if err := a.Instance(ctx, unmanaged, rev); !errors.Is(err, ErrNetworkChange) {
		t.Fatalf("powerState=Unmanaged: got %v, want ErrNetworkChange", err)
	}
	if len(events) != 0 {
		t.Fatalf("rejected network changes must not mutate instance, got events %v", events)
	}

	// 5. Succeeds via stop -> update -> start when allowRestart=true + AllowPower=true.
	if err := a.Instance(ctx, updated, rev); err != nil {
		t.Fatalf("authorized network change failed: %v", err)
	}
	wantEvents := []string{"stop", "update", "start"}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("mutation order: got %v, want %v", events, wantEvents)
	}
	f.change(func(s *fixture) {
		if s.workload.StatusCode != api.Running {
			t.Fatalf("expected instance to be Running after network change, got %v", s.workload.StatusCode)
		}
		nic := s.workload.Devices["eth0"]
		if nic["type"] != "nic" || nic["network"] != "other" ||
			nic["ipv4.address"] != "10.2.3.4" || nic["ipv6.address"] != "fd00::4" {
			t.Fatalf("unexpected eth0 after network change: %+v", nic)
		}
	})
}

func TestWrappedInstanceUpdateAcceptsStoppedNetworkChange(t *testing.T) {
	// BoundInstance validates checkNetworkChange against desired.Spec, stops the
	// instance, and then calls a.instance(ctx, renderLaunch(...), rev, true)
	// where renderLaunch sets PowerState = "Unmanaged". Verify the wrapped path
	// applies the eth0 update cleanly once the instance is stopped.
	a, f, _, rev, _ := testApplier(t)
	ctx := t.Context()

	desired := desiredInstance()
	allowTrue := true
	desired.Spec.AllowRestart = &allowTrue
	desired.Spec.NetworkRef = &manifest.NetworkReference{Kind: manifest.NetworkKind, Name: "services"}
	desired.Spec.IPv4Address = "10.1.2.3"
	desired.Spec.Incus = desired.Spec.WithNetwork()
	if err := a.Instance(ctx, desired, rev); err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		s.workload.Config["image.type"] = "oci"
		s.workload.ExpandedConfig = s.workload.Config
		s.workload.ExpandedDevices = s.workload.Devices
	})

	// Stop the instance as BoundInstance does when networkChanged is true.
	if err := a.power(ctx, instanceKey, rev, "Stopped", nil); err != nil {
		t.Fatal(err)
	}

	next := desired
	next.Spec.NetworkRef = &manifest.NetworkReference{Kind: manifest.NetworkKind, Name: "other"}
	next.Spec.IPv4Address = "10.2.3.4"
	next.Spec.Incus = next.Spec.WithNetwork()
	rendered := renderLaunch(next, api.DevicesMap{}, "/ops-init/wrapper")

	if err := a.instance(ctx, rendered, rev, true); err != nil {
		t.Fatalf("wrapped instance network update failed: %v", err)
	}
	f.change(func(s *fixture) {
		nic := s.workload.Devices["eth0"]
		if nic["type"] != "nic" || nic["network"] != "other" || nic["ipv4.address"] != "10.2.3.4" {
			t.Fatalf("unexpected eth0 after wrapped update: %+v", nic)
		}
	})
}

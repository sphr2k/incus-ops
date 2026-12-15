package reconcile

import (
	"errors"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestForcedStopAllowedOnlyWithRestartPermission(t *testing.T) {
	yes, no := true, false
	for _, test := range []struct {
		name       string
		spec       manifest.InstanceSpec
		allowPower bool
		management bool
		want       bool
	}{
		{name: "restart permitted", spec: manifest.InstanceSpec{PowerState: "Running", AllowRestart: &yes}, allowPower: true, want: true},
		{name: "stopped desired", spec: manifest.InstanceSpec{PowerState: "Stopped", AllowRestart: &yes}, allowPower: true, want: true},
		{name: "restart refused", spec: manifest.InstanceSpec{PowerState: "Running", AllowRestart: &no}, allowPower: true},
		{name: "restart unset", spec: manifest.InstanceSpec{PowerState: "Running"}, allowPower: true},
		{name: "unmanaged", spec: manifest.InstanceSpec{PowerState: "Unmanaged", AllowRestart: &yes}, allowPower: true},
		{name: "power not allowed", spec: manifest.InstanceSpec{PowerState: "Running", AllowRestart: &yes}},
		{name: "management role", spec: manifest.InstanceSpec{PowerState: "Running", AllowRestart: &yes}, allowPower: true, management: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			instanceName := name
			if test.management {
				instanceName = "ops-reconciler"
			}
			key := manifest.Identity{Kind: manifest.InstanceKind, Project: project, Name: instanceName}
			if got := forcedStopAllowed(key, test.spec, test.allowPower); got != test.want {
				t.Fatalf("forcedStopAllowed = %v, want %v", got, test.want)
			}
		})
	}
}

// ignoringGuestApplier starts the workload and makes its guest ignore clean
// stop requests, so each clean stop ends failed with the instance still running.
func ignoringGuestApplier(t *testing.T) (*Applier, *fixture, journal.Revision) {
	t.Helper()
	a, f, _, rev, _ := testApplier(t)
	if err := a.Instance(t.Context(), desiredInstance(), rev); err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		if s.workload == nil || s.workload.StatusCode != api.Running {
			t.Fatal("workload is not running after create")
		}
		s.ignoreCleanStop = true
	})
	return a, f, rev
}

// stoppingInstance declares the workload Stopped with the given restart permission.
func stoppingInstance(allowRestart *bool) manifest.Instance {
	instance := desiredInstance()
	instance.Spec.PowerState = "Stopped"
	instance.Spec.AllowRestart = allowRestart
	return instance
}

func TestIgnoredCleanStopIsForcedOnLaterPass(t *testing.T) {
	a, f, rev := ignoringGuestApplier(t)
	ctx := t.Context()
	allow := true
	stop := stoppingInstance(&allow)

	if err := a.Instance(ctx, stop, rev); !errors.Is(err, ErrOperation) {
		t.Fatalf("first pass: want a clean stop without effect, got %v", err)
	}
	f.change(func(s *fixture) {
		if s.workload.StatusCode != api.Running || s.cleanStops != 1 || s.forcedStops != 0 {
			t.Fatalf("after clean pass: status %v, clean %d, forced %d", s.workload.StatusCode, s.cleanStops, s.forcedStops)
		}
	})

	if err := a.Instance(ctx, stop, rev); err != nil {
		t.Fatalf("second pass: want the forced stop to succeed, got %v", err)
	}
	f.change(func(s *fixture) {
		if s.workload.StatusCode != api.Stopped || s.cleanStops != 1 || s.forcedStops != 1 {
			t.Fatalf("after forced pass: status %v, clean %d, forced %d", s.workload.StatusCode, s.cleanStops, s.forcedStops)
		}
	})

	// A successful start ends the record, so the next stop is clean again.
	if err := a.Instance(ctx, desiredInstance(), rev); err != nil {
		t.Fatalf("start pass: %v", err)
	}
	if err := a.Instance(ctx, stop, rev); !errors.Is(err, ErrOperation) {
		t.Fatalf("stop after restart: want a clean attempt, got %v", err)
	}
	f.change(func(s *fixture) {
		if s.cleanStops != 2 || s.forcedStops != 1 {
			t.Fatalf("stop after restart: clean %d, forced %d", s.cleanStops, s.forcedStops)
		}
	})
}

func TestIgnoredCleanStopIsNeverForcedWithoutRestartPermission(t *testing.T) {
	refused, unset := false, (*bool)(nil)
	for _, test := range []struct {
		name  string
		allow *bool
	}{
		{name: "restart refused", allow: &refused},
		{name: "restart unset", allow: unset},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, f, rev := ignoringGuestApplier(t)
			for pass := 1; pass <= 3; pass++ {
				if err := a.Instance(t.Context(), stoppingInstance(test.allow), rev); !errors.Is(err, ErrOperation) {
					t.Fatalf("pass %d: want a clean stop without effect, got %v", pass, err)
				}
			}
			f.change(func(s *fixture) {
				if s.workload.StatusCode != api.Running || s.cleanStops != 3 || s.forcedStops != 0 {
					t.Fatalf("status %v, clean %d, forced %d", s.workload.StatusCode, s.cleanStops, s.forcedStops)
				}
			})
		})
	}
}

func TestUnmanagedInstanceIsNeverStoppedOrForced(t *testing.T) {
	a, f, rev := ignoringGuestApplier(t)
	allow := true
	instance := stoppingInstance(&allow)
	instance.Spec.PowerState = "Unmanaged"
	if err := a.Instance(t.Context(), instance, rev); err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		if s.workload.StatusCode != api.Running || s.cleanStops != 0 || s.forcedStops != 0 {
			t.Fatalf("status %v, clean %d, forced %d", s.workload.StatusCode, s.cleanStops, s.forcedStops)
		}
	})
}

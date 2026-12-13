package reconcile

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestLifecyclePowerRepairsManualStopOnlyForRunning(t *testing.T) {
	for _, tc := range []struct {
		power string
		want  api.StatusCode
	}{
		{power: "Running", want: api.Running},
		{power: "Stopped", want: api.Stopped},
		{power: "Unmanaged", want: api.Stopped},
	} {
		t.Run(tc.power, func(t *testing.T) {
			a, daemon, _, rev, _ := testApplier(t)
			instance := desiredInstance()
			instance.APIVersion = manifest.LifecycleVersion
			instance.Spec.PowerState = "Unmanaged"
			if err := a.Instance(t.Context(), instance, rev); err != nil {
				t.Fatal(err)
			}
			daemon.change(func(f *fixture) {
				f.workload.StatusCode = api.Running
				f.etag++
			})
			instance.Spec.PowerState = tc.power
			if err := a.Instance(t.Context(), instance, rev); err != nil {
				t.Fatal(err)
			}
			daemon.change(func(f *fixture) {
				f.workload.StatusCode = api.Stopped
				f.etag++
			})
			if err := a.Instance(t.Context(), instance, rev); err != nil {
				t.Fatal(err)
			}
			daemon.change(func(f *fixture) {
				if f.workload.StatusCode != tc.want {
					t.Fatalf("power after manual stop: got %v, want %v", f.workload.StatusCode, tc.want)
				}
			})
		})
	}
}

func TestPowerStartRequiresAuthorizationAtDispatch(t *testing.T) {
	a, daemon, store, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	instance.Spec.PowerState = "Unmanaged"
	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatal(err)
	}
	unavailable := errors.New("fixture material unavailable")
	checked := false
	if err := a.powerWithPolicy(ctx, instanceKey, rev, "Running", nil, func(ctx context.Context) error {
		checked = true
		entry, err := store.Get(ctx, instanceKey)
		if err != nil || entry.Pending == nil || entry.Pending.Phase != journal.Submitting {
			t.Fatalf("authorization outside native dispatch: %+v, %v", entry.Pending, err)
		}
		return unavailable
	}, nil); !errors.Is(err, unavailable) || !checked {
		t.Fatalf("start authorization returned %v", err)
	}
	daemon.change(func(f *fixture) {
		if f.changeCount != 1 || f.workload.StatusCode != api.Stopped {
			t.Fatal("an unavailable provider authorized a native start")
		}
	})
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Pending != nil {
		t.Fatalf("rejected start left a pending native operation: %+v, %v", entry.Pending, err)
	}
}

func TestPowerStopRejectionAllowsLaterSubmission(t *testing.T) {
	a, daemon, store, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	instance.Spec.PowerState = "Running"
	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(f *fixture) {
		f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPut && r.URL.Path == "/1.0/instances/"+name+"/state" {
				replyError(w, http.StatusForbidden)
				return true
			}
			return false
		}
	})
	if err := a.power(ctx, instanceKey, rev, "Stopped", nil); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("stop rejection: %v", err)
	}
	if entry, err := store.Get(ctx, instanceKey); err != nil || entry.Pending != nil {
		t.Fatalf("rejected stop retained an intent: %+v, %v", entry.Pending, err)
	}
	daemon.change(func(f *fixture) { f.intercept = nil })
	if err := a.power(ctx, instanceKey, rev, "Stopped", nil); err != nil {
		t.Fatal(err)
	}
}

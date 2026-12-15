//go:build linux || darwin

package reconcile

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/initwrap"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	boundEntrypoint = "/bin/app"
	boundEnv        = "APP_KEY"
	wrapperVolume   = "ops-launch-wrapper"
	contractVolume  = "ops-launch-contracts"
	socketVolume    = "ops-sockets"
)

// boundRun is a secret-bound instance that BoundInstance has launched once
// through the fake native server. Its current run is the one a recovery judges.
type boundRun struct {
	t           *testing.T
	a           *Applier
	f           *fixture
	rev         journal.Revision
	desired     manifest.Instance
	volumes     *LaunchVolumes
	grant       policy.Binding
	publication policy.Revision
	refresh     *BoundRefresh
	// judged is the run start that the recovery reports, consulted counts
	// how often it was asked, and powered records each native power status.
	judged    time.Time
	consulted int
	powered   []api.StatusCode
}

// startBoundRun holds a stopped OCI container for a binding and launches it
// once, so that the instance matches its launch when a recovery is judged.
func startBoundRun(t *testing.T) *boundRun {
	t.Helper()
	ctx := t.Context()
	a, f, store, initial, _ := testApplier(t)
	desired := desiredInstance()
	(*desired.Spec.Incus.Config)["oci.entrypoint"] = boundEntrypoint
	if err := a.Instance(ctx, desired, initial); err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		s.workload.Config["image.type"] = "oci"
		s.workload.ExpandedConfig = s.workload.Config
	})
	rev, err := store.ActivateSnapshotWithBindings(ctx, initial, strings.Repeat("b", 40), 1, []manifest.Identity{instanceKey})
	if err != nil {
		t.Fatal(err)
	}
	allow := true
	desired.Spec.AllowRestart = &allow
	if err := a.StageInstance(ctx, desired, rev); err != nil {
		t.Fatalf("hold the instance for its binding: %v", err)
	}
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Applied == nil {
		t.Fatalf("held instance has no ownership: %v", err)
	}
	pub, err := store.PreparePolicy(ctx, rev, uuid.New(), []policy.Binding{{
		Project: project, Instance: name, ResourceID: entry.Applied.Marker.Resource,
		Provider: policy.Doppler, Env: map[string]string{boundEnv: "FIXTURE_KEY"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := policy.DecodeBundle(pub.Data)
	if err != nil || len(snapshot.Bundle.Bindings) != 1 {
		t.Fatalf("publish the binding: %v", err)
	}
	volumes, err := OpenLaunchVolumes(LaunchConfig{Pool: pool, Wrapper: wrapperVolume, Contracts: contractVolume,
		Sockets: socketVolume, ContractDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = volumes.Close() })
	run := &boundRun{t: t, a: a, f: f, rev: rev, desired: desired, volumes: volumes,
		grant: snapshot.Bundle.Bindings[0], publication: pub.Revision}
	contract, err := initwrap.Contract{Version: policy.Version, BindingID: run.grant.ID, MinGeneration: run.publication.Generation,
		Socket: socketTarget + "/" + policy.SocketFile, Argv: []string{boundEntrypoint}, ExpectedEnv: []string{boundEnv}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		s.afterPower = func(*http.Request) { run.powered = append(run.powered, s.workload.StatusCode) }
		// The fake does not expand devices. Without a profile an instance's
		// expanded devices are its own, so they follow every request.
		s.intercept = func(http.ResponseWriter, *http.Request) bool {
			s.workload.ExpandedDevices = s.workload.Devices
			return false
		}
		s.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			if rest, ok := strings.CutPrefix(r.URL.Path, "/1.0/storage-pools/"+pool+"/volumes/custom/"); ok {
				volume, file := strings.CutSuffix(rest, "/files")
				switch {
				case file && volume == contractVolume:
					w.Header().Set("X-Incus-type", "file")
					w.Header().Set("X-Incus-mode", "0444")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(contract)
				case !file && slices.Contains([]string{wrapperVolume, contractVolume, socketVolume}, volume):
					reply(w, http.StatusOK, api.StorageVolume{Name: volume, Type: "custom", ContentType: "filesystem",
						StorageVolumePut: api.StorageVolumePut{Config: map[string]string{"security.shifted": "true"}}})
				default:
					return false
				}
				return true
			}
			if r.URL.Path == "/1.0/instances/"+name+"/files" {
				w.Header().Set("X-Incus-type", "directory")
				reply(w, http.StatusOK, []string{})
				return true
			}
			return false
		}
	})
	run.refresh = &BoundRefresh{
		Pacer:   &StartPacer{},
		Changed: func(context.Context) ChangedScopes { return ChangedScopes{Recover: true} },
		Consume: func(context.Context, string) (bool, error) {
			t.Error("a recovery claimed a change")
			return false, nil
		},
		LiveApplied: func(context.Context) error { return nil },
		RecoverStartup: func(context.Context) (time.Time, bool) {
			run.consulted++
			return run.judged, true
		},
	}
	if err := a.BoundInstance(ctx, desired, rev, volumes, run.grant, run.publication, run.refresh); err != nil {
		t.Fatalf("launch the bound instance: %v", err)
	}
	entry, err = store.Get(ctx, instanceKey)
	if err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		if s.workload.StatusCode != api.Running || entry.Launch == nil {
			t.Fatalf("launch left the instance %v with launch %v", s.workload.StatusCode, entry.Launch)
		}
	})
	run.powered, run.consulted = nil, 0
	run.refresh.Pacer.Confirm()
	return run
}

// setRunStart gives the native instance the start time of its current run.
func (r *boundRun) setRunStart(at time.Time) {
	r.f.change(func(s *fixture) { s.workload.LastUsedAt = at })
}

// attemptRecovery runs BoundInstance with the given desired spec and reports its error.
func (r *boundRun) attemptRecovery(desired manifest.Instance) error {
	return r.a.BoundInstance(r.t.Context(), desired, r.rev, r.volumes, r.grant, r.publication, r.refresh)
}

// A recovery that is due and admitted stops the judged run once, arms the
// pacer once, and starts the workload without a second pacing wait. It must
// fail if the admission gate, the run-start predicate or the recovering skip
// is removed.
func TestBoundRecoveryStopsAdmittedRunOnce(t *testing.T) {
	started := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	run := startBoundRun(t)
	run.setRunStart(started)
	run.judged = started
	if err := run.attemptRecovery(run.desired); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	if run.consulted != 1 || !slices.Equal(run.powered, []api.StatusCode{api.Stopped, api.Running}) {
		t.Fatalf("recovery consulted %d times and powered %v, want one stop and one start", run.consulted, run.powered)
	}
	if pacer := run.refresh.Pacer; pacer.wait != policy.StartupWindow || !pacer.notBefore.After(time.Now()) {
		t.Fatalf("recovery pacing wait %s until %s, want a single arm of %s", pacer.wait, pacer.notBefore, policy.StartupWindow)
	}
}

// A pacer that does not admit a start leaves the judged run alone.
func TestBoundRecoveryWaitsForPacer(t *testing.T) {
	started := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	run := startBoundRun(t)
	run.setRunStart(started)
	run.judged = started
	run.refresh.Pacer.Arm(time.Now())
	if err := run.attemptRecovery(run.desired); err != nil {
		t.Fatalf("paced recovery: %v", err)
	}
	if run.consulted != 0 || len(run.powered) != 0 {
		t.Fatalf("paced recovery consulted %d times and powered %v", run.consulted, run.powered)
	}
}

// A run replaced between the judgment and the stop is not stopped. Its start
// differs from the one that was judged, so the stop is refused.
func TestBoundRecoveryDoesNotStopReplacedRun(t *testing.T) {
	judged := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	run := startBoundRun(t)
	run.setRunStart(judged.Add(time.Minute))
	run.judged = judged
	run.refresh.Pacer.Confirm()
	if err := run.attemptRecovery(run.desired); !errors.Is(err, ErrLaunch) {
		t.Fatalf("replaced run returned %v, want ErrLaunch", err)
	}
	if run.consulted != 1 || len(run.powered) != 0 {
		t.Fatalf("replaced run consulted %d times and powered %v", run.consulted, run.powered)
	}
}

// Without restart authorization a recovery is not even considered.
func TestBoundRecoveryNeedsRestartAuthorization(t *testing.T) {
	started := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	forbidden := false
	run := startBoundRun(t)
	run.setRunStart(started)
	run.judged = started
	run.refresh.Pacer.Confirm()
	unauthorized := run.desired
	unauthorized.Spec.AllowRestart = &forbidden
	if err := run.attemptRecovery(unauthorized); err != nil {
		t.Fatalf("unauthorized recovery: %v", err)
	}
	if run.consulted != 0 || len(run.powered) != 0 || run.refresh.Pacer.wait != 0 {
		t.Fatalf("unauthorized recovery consulted %d times, powered %v, pacer %s", run.consulted, run.powered, run.refresh.Pacer.wait)
	}
}

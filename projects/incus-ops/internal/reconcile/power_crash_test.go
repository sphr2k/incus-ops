package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const powerCrashExit = 94

type powerCrashConfig struct {
	Native                  incusapi.Config
	DB                      string
	Owner                   journal.Binding
	Source                  journal.Revision
	Policy                  policy.Revision
	BindingID               string
	Session, Startup, Event uuid.UUID
	Target, Boundary        string
}

func (c powerCrashConfig) claim(ctx context.Context, store *journal.Journal) (journal.RefreshClaim, error) {
	return store.PrepareRefreshClaim(ctx, c.Source, c.BindingID, c.Policy, c.Session, c.Startup, c.Event, policy.ActivationRestart)
}

func TestRefreshPowerCrashRecovery(t *testing.T) {
	for _, test := range []struct {
		target, boundary string
		applied          bool
	}{
		{target: "Stopped", boundary: "claim reserved"},
		{target: "Stopped", boundary: "claim consumed"},
		{target: "Stopped", boundary: "before dispatch"},
		{target: "Stopped", boundary: "response lost", applied: true},
		{target: "Stopped", boundary: "before readback", applied: true},
		{target: "Running", boundary: "before dispatch"},
		{target: "Running", boundary: "response lost", applied: true},
		{target: "Running", boundary: "before readback", applied: true},
	} {
		t.Run(test.target+"/"+test.boundary, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			f, native := testNativeConfig(t)
			writer := testNativeWriter(t, native)
			dir := t.TempDir()
			c := powerCrashConfig{
				Native: native, DB: filepath.Join(dir, "journal.db"),
				Owner:   journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()},
				Session: uuid.New(), Startup: uuid.New(), Event: uuid.New(), Target: test.target, Boundary: test.boundary,
			}
			store, err := journal.Initialize(ctx, c.DB, c.Owner)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()
			c.Source, err = store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, []manifest.Identity{instanceKey})
			if err != nil {
				t.Fatal(err)
			}
			allow := func(context.Context, manifest.Identity, journal.Revision) error { return nil }
			setup, err := New(writer, store, allow, Options{AllowPower: true})
			if err != nil {
				t.Fatal(err)
			}
			desired := desiredInstance()
			initial, target := api.Stopped, api.Running
			if test.target == "Stopped" {
				initial, target = api.Running, api.Stopped
			} else {
				desired.Spec.PowerState = "Unmanaged"
			}
			if err := setup.Instance(ctx, desired, c.Source); err != nil {
				t.Fatal(err)
			}
			entry, err := store.Get(ctx, instanceKey)
			if err != nil || entry.Applied == nil {
				t.Fatalf("seed owned instance: %v", err)
			}
			pub, err := store.PreparePolicy(ctx, c.Source, uuid.New(), []policy.Binding{{
				Project: project, Instance: name, ResourceID: entry.Applied.Marker.Resource,
				Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "FIXTURE"}, RefreshInterval: time.Minute,
			}})
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := policy.DecodeBundle(pub.Data)
			if err != nil || len(snapshot.Bundle.Bindings) != 1 {
				t.Fatalf("seed policy binding: %v", err)
			}
			c.Policy, c.BindingID = pub.Revision, snapshot.Bundle.Bindings[0].ID
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			reached := make(chan struct{})
			pause := func(r *http.Request) {
				close(reached)
				<-r.Context().Done()
			}
			var baseline int
			f.change(func(s *fixture) {
				baseline = s.changeCount
				if s.workload.StatusCode != initial {
					t.Fatalf("wrong initial native power status: %v", s.workload.StatusCode)
				}
				switch test.boundary {
				case "response lost":
					s.afterPower = pause
				case "before readback":
					s.extraRoute = func(_ http.ResponseWriter, r *http.Request) bool {
						if !strings.HasPrefix(r.URL.Path, "/1.0/operations/") {
							return false
						}
						pause(r)
						return true
					}
				}
			})
			runPowerCrashChild(t, ctx, dir, c, reached, test.applied)
			f.change(func(s *fixture) {
				s.afterPower, s.extraRoute = nil, nil
			})

			reopened, err := journal.Open(ctx, c.DB, c.Owner)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reopened.Close() }()
			claim, err := c.claim(ctx, reopened)
			if err != nil || claim.Consumed != (test.boundary != "claim reserved") {
				t.Fatalf("incorrect replay admission after crash: consumed=%t, err=%v", claim.Consumed, err)
			}
			crashState, crashWrites := initial, baseline
			if test.applied {
				crashState, crashWrites = target, baseline+1
			}
			f.change(func(s *fixture) {
				if s.changeCount != crashWrites || s.workload.StatusCode != crashState {
					t.Fatalf("unexpected state at crash: status %v, writes %d", s.workload.StatusCode, s.changeCount)
				}
			})
			serveAuthoritativeOperations(f, "{}")
			recovery, err := New(writer, reopened, allow, Options{AllowPower: true})
			if err != nil {
				t.Fatal(err)
			}
			// A consumed refresh claim cannot be replayed. Reconcile only the current
			// declaration, which still wants the original power on claim-only crashes.
			if test.boundary != "claim reserved" && test.boundary != "claim consumed" {
				desired.Spec.PowerState = test.target
				// Updating the power declaration may also update its ownership marker.
				// Count only power requests and confirm no declarations are replayed.
				expectedPower := 0
				if !test.applied {
					expectedPower++
				}
				powerWrites := 0
				f.change(func(s *fixture) {
					s.afterPower = func(*http.Request) { powerWrites++ }
				})
				if err := recovery.Instance(ctx, desired, c.Source); err != nil {
					t.Fatal(err)
				}
				f.change(func(s *fixture) {
					if powerWrites != expectedPower || s.changeCount > crashWrites+expectedPower+1 ||
						s.workload.Config["limits.cpu"] != "1" {
						t.Fatalf("unexpected writes for current declaration: power=%d, total=%d", powerWrites, s.changeCount)
					}
					crashWrites = s.changeCount
				})
				crashState = target
			}
			for range 2 {
				if err := recovery.Instance(ctx, desired, c.Source); err != nil {
					t.Fatalf("reconcile current desired power: %v", err)
				}
			}
			f.change(func(s *fixture) {
				if s.changeCount != crashWrites || s.workload.StatusCode != crashState {
					t.Fatalf("unexpected reconciliation after crash: status %v, writes %d, want %d", s.workload.StatusCode, s.changeCount, crashWrites)
				}
			})
		})
	}
}

func runPowerCrashChild(t *testing.T, ctx context.Context, dir string, config powerCrashConfig, reached <-chan struct{}, kill bool) {
	t.Helper()
	path := filepath.Join(dir, "child.json")
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRefreshPowerCrashProcess$")
	child.Env = append(os.Environ(), "INCUS_OPS_POWER_CRASH_FIXTURE="+path)
	output, err := os.Create(filepath.Join(dir, "child.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = output.Close() }()
	child.Stdout, child.Stderr = output, output
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	if kill {
		select {
		case <-reached:
			if err := child.Process.Kill(); err != nil {
				t.Fatal(err)
			}
		case err := <-done:
			log, _ := os.ReadFile(output.Name())
			t.Fatalf("child exited before the native crash boundary: %v\n%s", err, log)
		case <-ctx.Done():
			t.Fatal("child did not reach the native crash boundary")
		}
	}
	err = <-done
	var exit *exec.ExitError
	want := powerCrashExit
	if kill {
		want = -1
	}
	if !errors.As(err, &exit) || exit.ExitCode() != want {
		log, _ := os.ReadFile(output.Name())
		t.Fatalf("child did not crash at %q: %v\n%s", config.Boundary, err, log)
	}
}

func TestRefreshPowerCrashProcess(t *testing.T) {
	path := os.Getenv("INCUS_OPS_POWER_CRASH_FIXTURE")
	if path == "" {
		t.Skip("subprocess fixture")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c powerCrashConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store, err := journal.Open(ctx, c.DB, c.Owner)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	claim, err := c.claim(ctx, store)
	if err != nil || claim.Consumed {
		t.Fatalf("reserve refresh claim: %v", err)
	}
	if c.Boundary == "claim reserved" {
		os.Exit(powerCrashExit)
	}
	if consumed, err := store.ConsumeRefreshClaim(ctx, c.Source, c.BindingID, claim); err != nil || !consumed {
		t.Fatalf("consume refresh claim: %v", err)
	}
	if c.Boundary == "claim consumed" {
		os.Exit(powerCrashExit)
	}
	writer := testNativeWriter(t, c.Native)
	applier, err := New(writer, store, func(context.Context, manifest.Identity, journal.Revision) error {
		if c.Boundary == "before dispatch" {
			os.Exit(powerCrashExit)
		}
		return nil
	}, Options{AllowPower: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Fatalf("native power request returned before simulated crash: %v", applier.power(ctx, instanceKey, c.Source, c.Target, nil))
}

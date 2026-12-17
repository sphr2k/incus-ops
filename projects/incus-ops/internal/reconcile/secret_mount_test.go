//go:build linux || darwin

package reconcile

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/initwrap"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const secretTreeRoot = "/etc/app/tls"

// declareSecretTree adds a certificate file tree outside /dev/shm to a
// running bound instance, as a later Git revision would. incusStatus is how
// the fake Incus answers an update carrying the tmpfs disk; 0 accepts it.
func declareSecretTree(t *testing.T, run *boundRun, incusStatus int) {
	t.Helper()
	run.grant.Files = map[string]string{secretTreeRoot + "/tls.key": "fixture-selector"}
	run.grant.MountRoots = []string{secretTreeRoot}
	(*run.desired.Spec.Incus.Config)["oci.uid"] = "1000"
	(*run.desired.Spec.Incus.Config)["oci.gid"] = "1000"
	contract, err := initwrap.Contract{Version: policy.Version, BindingID: run.grant.ID, MinGeneration: run.publication.Generation,
		Socket: socketTarget + "/" + policy.SocketFile, Argv: []string{boundEntrypoint}, ExpectedEnv: []string{boundEnv},
		ExpectedFiles: []string{secretTreeRoot + "/tls.key"}, MountRoots: []string{secretTreeRoot}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	run.refresh.Changed = func(context.Context) ChangedScopes { return ChangedScopes{} }
	run.f.change(func(s *fixture) {
		routes, expand := s.extraRoute, s.intercept
		s.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/1.0/storage-pools/"+pool+"/volumes/custom/"+contractVolume+"/files" {
				w.Header().Set("X-Incus-type", "file")
				w.Header().Set("X-Incus-mode", "0444")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(contract)
				return true
			}
			return routes(w, r)
		}
		s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if incusStatus != 0 && r.Method == http.MethodPut && r.URL.Path == "/1.0/instances/"+name {
				// Incus 7.7 answers a project restriction with a plain error.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(incusStatus)
				_, _ = fmt.Fprintf(w, `{"type":"error","error_code":%d,"error":%q}`, incusStatus,
					`Failed checking if instance update allowed: Invalid device "`+secretMountDeviceName(secretTreeRoot)+
						`" on container "`+name+`" of project "`+project+`": Attaching disks not backed by a pool is forbidden`)
				return true
			}
			return expand(w, r)
		}
	})
}

// A project that forbids the tmpfs disk is recognised before the instance is
// stopped for the launch change: the run of #677 continues untouched.
func TestForbiddenSecretMountLeavesInstanceRunning(t *testing.T) {
	for label, config := range map[string]map[string]string{
		"default":   {"restricted": "true"},
		"managed":   {"restricted": "true", "restricted.devices.disk": "managed"},
		"block":     {"restricted": "true", "restricted.devices.disk": "block"},
		"allowlist": {"restricted": "true", "restricted.devices.disk": "allow", "restricted.devices.disk.paths": "/srv"},
	} {
		t.Run(label, func(t *testing.T) {
			run := startBoundRun(t)
			declareSecretTree(t, run, http.StatusInternalServerError)
			var writes int
			run.f.change(func(s *fixture) {
				s.projectConfig = config
				writes = s.changeCount
			})
			before, err := run.a.journal.Get(t.Context(), instanceKey)
			if err != nil || before.Launch == nil {
				t.Fatalf("launch before the attempt: %v", err)
			}

			if err := run.attemptRecovery(run.desired); !errors.Is(err, ErrSecretMountForbidden) {
				t.Fatalf("forbidden tmpfs disk returned %v", err)
			}
			after, err := run.a.journal.Get(t.Context(), instanceKey)
			if err != nil || after.Launch == nil || *after.Launch != *before.Launch {
				t.Fatalf("the launch contract was replaced: %v", err)
			}
			run.f.change(func(s *fixture) {
				if s.workload.StatusCode != api.Running || len(run.powered) != 0 || s.changeCount != writes {
					t.Fatalf("instance is %v after power changes %v and %d writes", s.workload.StatusCode, run.powered, s.changeCount-writes)
				}
			})
		})
	}
}

// A project that admits the disk gets it: the instance restarts with the
// tmpfs mount.
func TestAllowedSecretMountIsApplied(t *testing.T) {
	for label, config := range map[string]map[string]string{
		"unrestricted": nil,
		"allow":        {"restricted": "true", "restricted.devices.disk": "allow"},
	} {
		t.Run(label, func(t *testing.T) {
			run := startBoundRun(t)
			declareSecretTree(t, run, 0)
			run.f.change(func(s *fixture) { s.projectConfig = config })

			if err := run.attemptRecovery(run.desired); err != nil {
				t.Fatal(err)
			}
			run.f.change(func(s *fixture) {
				device := s.workload.Devices[secretMountDeviceName(secretTreeRoot)]
				if s.workload.StatusCode != api.Running || device["source"] != "tmpfs:" || device["path"] != secretTreeRoot {
					t.Fatalf("instance is %v with device %v", s.workload.StatusCode, device)
				}
			})
		})
	}
}

// A refusal the preflight cannot foresee still stops the instance first
// (#677 follow-up). The error then carries the Incus cause with the device.
func TestRefusedSubmissionCarriesNativeCause(t *testing.T) {
	for _, tc := range []struct {
		status int
		class  error
	}{
		{http.StatusInternalServerError, ErrRecovery},
		{http.StatusForbidden, ErrUnsupported},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			run := startBoundRun(t)
			declareSecretTree(t, run, tc.status)

			err := run.attemptRecovery(run.desired)
			var submit *SubmitError
			if !errors.Is(err, tc.class) || !errors.As(err, &submit) {
				t.Fatalf("refused tmpfs disk returned %v", err)
			}
			if submit.Action != journal.Update || !strings.Contains(submit.Cause, secretMountDeviceName(secretTreeRoot)) ||
				!strings.Contains(submit.Cause, "not backed by a pool") {
				t.Fatalf("cause: %s %q", submit.Action, submit.Cause)
			}
			run.f.change(func(s *fixture) {
				if s.workload.StatusCode != api.Stopped {
					t.Fatalf("instance is %v", s.workload.StatusCode)
				}
			})
		})
	}
}

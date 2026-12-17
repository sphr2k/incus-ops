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

// Confirms the incident of #677 against the fake Incus server: the instance
// is stopped for the launch change before Incus refuses the tmpfs disk, and
// it is not started again.
func TestRefusedSecretMountDiskStopsInstance(t *testing.T) {
	run := startBoundRun(t)
	declareSecretTree(t, run, http.StatusInternalServerError)
	run.refresh.Changed = func(context.Context) ChangedScopes { return ChangedScopes{} }

	err := run.attemptRecovery(run.desired)
	if !errors.Is(err, ErrRecovery) {
		t.Fatalf("refused tmpfs disk returned %v", err)
	}
	run.f.change(func(s *fixture) {
		if s.workload.StatusCode != api.Stopped || len(run.powered) != 1 {
			t.Fatalf("instance is %v after power changes %v", s.workload.StatusCode, run.powered)
		}
		for _, device := range s.workload.Devices {
			if device["source"] == "tmpfs:" {
				t.Fatal("refused device reached the instance")
			}
		}
	})
	if !strings.Contains(err.Error(), "not yet confirmed") {
		t.Fatalf("unexpected cause: %v", err)
	}
}

package reconcile

import (
	"net/http"
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func TestInstanceImageDefaultsReadsProcessOnceForSeveralLocalOverrides(t *testing.T) {
	a, daemon, _, _, _ := testApplier(t)
	fingerprint := strings.Repeat("d", 64)
	exports := 0
	gid := "2000"
	daemon.change(func(f *fixture) {
		f.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/1.0/images/" + fingerprint + "/export":
				exports++
				fixtureImageConfig(t, w, `{"process":{"args":["/bin/app"],"cwd":"/","user":{"uid":1000,"gid":1001}}}`)
				return true
			case "/1.0/profiles/default":
				reply(w, http.StatusOK, api.Profile{ProfilePut: api.ProfilePut{Config: api.ConfigMap{"oci.gid": gid}}})
				return true
			default:
				return false
			}
		}
	})
	spec := manifest.InstanceFields{Type: api.InstanceTypeContainer}
	live := &api.Instance{Type: string(api.InstanceTypeContainer), StatusCode: api.Stopped,
		InstancePut: api.InstancePut{Profiles: []string{"default"}, Config: api.ConfigMap{
			"image.type": "oci", "volatile.base_image": fingerprint, "oci.uid": "4242", "oci.gid": "4343",
		}}}
	defaults, err := InstanceImageDefaults(t.Context(), a.native.Client, live, spec, false)
	if err != nil {
		t.Fatal(err)
	}
	put, fields, changed, err := ownership.PlanManagedInstance(*live, spec, nil, defaults.Local)
	if err != nil || !changed || put.Config["oci.uid"] != "1000" || put.Config["oci.gid"] != "" {
		t.Fatalf("OCI identity plan = %+v, changed = %t, err = %v", put, changed, err)
	}
	if config := defaults.withProcessIdentity(nil); (*config)["oci.uid"] != "1000" || (*config)["oci.gid"] != "2000" {
		t.Fatalf("launch identity did not use effective defaults: %v", *config)
	}
	daemon.change(func(_ *fixture) {
		gid = "3000"
	})
	defaults.Local["oci.uid"] = "modified"
	defaults, err = InstanceImageDefaults(t.Context(), a.native.Client, live, spec, false)
	if err != nil || defaults.Local["oci.uid"] != "1000" || defaults.effective["oci.gid"] != "3000" {
		t.Fatalf("cached image defaults or fresh profile incorrect: %+v, %v", defaults, err)
	}
	daemon.change(func(_ *fixture) {
		if exports != 1 {
			t.Fatalf("image exports for UID and GID = %d, want 1", exports)
		}
	})
	live.InstancePut = put
	_, _, changed, err = ownership.PlanManagedInstance(*live, spec, fields, defaults.Local)
	if err != nil || changed {
		t.Fatalf("OCI second pass changed=%t err=%v", changed, err)
	}
}

func TestMissingOCIImageDoesNotBlockPowerOrLimits(t *testing.T) {
	a, daemon, _, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatal(err)
	}
	fingerprint := strings.Repeat("b", 64)
	daemon.change(func(f *fixture) {
		f.workload.Config["image.type"] = "oci"
		f.workload.Config["volatile.base_image"] = fingerprint
		f.workload.Config["oci.uid"] = "1000"
		f.workload.Config["oci.entrypoint"] = "/bin/app"
		f.workload.ExpandedConfig = f.workload.Config
		f.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/1.0/images/"+fingerprint+"/export" {
				return false
			}
			replyError(w, http.StatusNotFound)
			return true
		}
	})
	(*instance.Spec.Incus.Config)["limits.cpu"] = "2"
	for _, power := range []string{"Running", "Stopped", "Running"} {
		instance.Spec.PowerState = power
		if err := a.Instance(ctx, instance, rev); err != nil {
			t.Fatalf("power %s after removal of image: %v", power, err)
		}
		daemon.change(func(f *fixture) {
			cfg := f.workload.Config
			if f.workload.StatusCode.String() != power || cfg["limits.cpu"] != "2" ||
				cfg["oci.uid"] != "1000" || cfg["oci.entrypoint"] != "/bin/app" || cfg["volatile.base_image"] != fingerprint {
				t.Fatal("power or CPU update changed the existing OCI root or process")
			}
		})
	}
	live, err := a.read(ctx, instanceKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := InstanceImageDefaults(ctx, a.native.Client, live.instance, instance.Spec.Incus, true); err == nil {
		t.Fatal("missing image supplied an unproven secret mount identity")
	}
}

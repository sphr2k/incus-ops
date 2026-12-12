package reconcile

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func TestOCIGroupPlanningPreservesForeignOverrides(t *testing.T) {
	live := &api.Instance{Type: string(api.InstanceTypeContainer),
		InstancePut:    api.InstancePut{Config: api.ConfigMap{"oci.gid": "10001"}},
		ExpandedConfig: api.ConfigMap{"oci.gid": "10001"}}
	wanted := map[string]string{"oci.gid": "65532"}
	spec := manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &wanted}

	imageDefault := planOCIIdentityDefault(live, "oci.gid", "10001")
	put, fields, changed, err := ownership.PlanManagedInstance(*imageDefault, spec, nil)
	if err != nil || !changed || put.Config["oci.gid"] != "65532" || len(fields) != 1 {
		t.Fatalf("image default cannot be managed: fields=%v changed=%t err=%v", fields, changed, err)
	}
	if live.Config["oci.gid"] != "10001" || live.ExpandedConfig["oci.gid"] != "10001" {
		t.Fatal("planning mutated the original state")
	}
	foreign := planOCIIdentityDefault(live, "oci.gid", "1234")
	if _, _, _, err := ownership.PlanManagedInstance(*foreign, spec, nil); err == nil {
		t.Fatal("a foreign group override must remain protected")
	}
}

func TestOCIGroupChangeRefusesRunningWorkload(t *testing.T) {
	live := &api.Instance{Type: string(api.InstanceTypeContainer), StatusCode: api.Running,
		InstancePut:    api.InstancePut{Config: api.ConfigMap{"image.type": "oci", "oci.gid": "10001"}},
		ExpandedConfig: api.ConfigMap{"oci.gid": "10001"}}
	wanted := map[string]string{"oci.gid": "65532"}
	spec := manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &wanted}
	_, err := (&Applier{}).planOCIIdentity(context.Background(), resourceState{instance: live}, spec, journal.Entry{})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("running group change: got %v, want ErrUnsupported", err)
	}
}

func TestOCIUserPlanningPreservesForeignOverrides(t *testing.T) {
	live := &api.Instance{Type: string(api.InstanceTypeContainer),
		InstancePut:    api.InstancePut{Config: api.ConfigMap{"oci.uid": "10001"}},
		ExpandedConfig: api.ConfigMap{"oci.uid": "10001"}}
	wanted := map[string]string{"oci.uid": "4242"}
	spec := manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &wanted}

	imageDefault := planOCIIdentityDefault(live, "oci.uid", "10001")
	put, fields, changed, err := ownership.PlanManagedInstance(*imageDefault, spec, nil)
	if err != nil || !changed || put.Config["oci.uid"] != "4242" || len(fields) != 1 {
		t.Fatalf("image default cannot be managed: fields=%v changed=%t err=%v", fields, changed, err)
	}
	foreign := planOCIIdentityDefault(live, "oci.uid", "1234")
	if _, _, _, err := ownership.PlanManagedInstance(*foreign, spec, nil); err == nil {
		t.Fatal("a foreign user override must remain protected")
	}
}

func TestOCIUserChangeRefusesRunningWorkload(t *testing.T) {
	live := &api.Instance{Type: string(api.InstanceTypeContainer), StatusCode: api.Running,
		InstancePut:    api.InstancePut{Config: api.ConfigMap{"image.type": "oci", "oci.uid": "10001"}},
		ExpandedConfig: api.ConfigMap{"oci.uid": "10001"}}
	wanted := map[string]string{"oci.uid": "4242"}
	spec := manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &wanted}
	_, err := (&Applier{}).planOCIIdentity(context.Background(), resourceState{instance: live}, spec, journal.Entry{})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("running user change: got %v, want ErrUnsupported", err)
	}
}

func TestOCIIdentityPlanningExportsImageOnceForUserAndGroup(t *testing.T) {
	a, daemon, _, _, _ := testApplier(t)
	fingerprint := strings.Repeat("d", 64)
	exports := 0
	daemon.change(func(f *fixture) {
		f.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/1.0/images/"+fingerprint+"/export" {
				return false
			}
			exports++
			fixtureImageConfig(t, w, `{"process":{"args":["/bin/app"],"cwd":"/","user":{"uid":1000,"gid":1001}}}`)
			return true
		}
	})
	wanted := map[string]string{"oci.uid": "4242", "oci.gid": "4343"}
	spec := manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &wanted}
	live := &api.Instance{Type: string(api.InstanceTypeContainer), StatusCode: api.Stopped,
		InstancePut: api.InstancePut{Config: api.ConfigMap{
			"image.type": "oci", "volatile.base_image": fingerprint, "oci.uid": "1000", "oci.gid": "1001",
		}}}
	planned, err := a.planOCIIdentity(t.Context(), resourceState{instance: live}, spec, journal.Entry{})
	if err != nil {
		t.Fatal(err)
	}
	put, _, changed, err := ownership.PlanManagedInstance(*planned.instance, spec, nil)
	if err != nil || !changed || put.Config["oci.uid"] != "4242" || put.Config["oci.gid"] != "4343" {
		t.Fatalf("owned OCI identity plan = %+v, changed = %t, err = %v", put, changed, err)
	}
	daemon.change(func(_ *fixture) {
		if exports != 1 {
			t.Fatalf("image exports for UID and GID = %d, want 1", exports)
		}
	})
	live.Config["oci.gid"] = "9999"
	planned, err = a.planOCIIdentity(t.Context(), resourceState{instance: live}, spec, journal.Entry{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ownership.PlanManagedInstance(*planned.instance, spec, nil); err == nil {
		t.Fatal("foreign group override became managed")
	}
}

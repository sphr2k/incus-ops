package reconcile

import (
	"testing"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func TestOCIGroupPlanningPreservesForeignOverrides(t *testing.T) {
	live := &api.Instance{Type: string(api.InstanceTypeContainer),
		InstancePut:    api.InstancePut{Config: api.ConfigMap{"oci.gid": "10001"}},
		ExpandedConfig: api.ConfigMap{"oci.gid": "10001"}}
	wanted := map[string]string{"oci.gid": "65532"}
	spec := manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &wanted}

	imageDefault := planOCIGroupDefault(live, "10001")
	put, fields, changed, err := ownership.PlanManagedInstance(*imageDefault, spec, nil)
	if err != nil || !changed || put.Config["oci.gid"] != "65532" || len(fields) != 1 {
		t.Fatalf("image default cannot be managed: fields=%v changed=%t err=%v", fields, changed, err)
	}
	if live.Config["oci.gid"] != "10001" || live.ExpandedConfig["oci.gid"] != "10001" {
		t.Fatal("planning mutated the original state")
	}
	foreign := planOCIGroupDefault(live, "1234")
	if _, _, _, err := ownership.PlanManagedInstance(*foreign, spec, nil); err == nil {
		t.Fatal("a foreign group override must remain protected")
	}
}

package reconcile

import (
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestLaunchDevicesUseDesiredProcessIdentity(t *testing.T) {
	live := &api.Instance{ExpandedConfig: api.ConfigMap{"oci.uid": "10001", "oci.gid": "10001"}}
	desired := map[string]string{"oci.uid": "4242", "oci.gid": "65532"}
	volumes := &LaunchVolumes{cfg: LaunchConfig{Pool: "local", Wrapper: "ops-init", Contracts: "ops-contracts", Sockets: "ops-sockets"}}
	launch := journal.Launch{BindingID: "b-fixture"}

	devices, err := launchDevices(volumes, launch, live, &desired, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	secret := devices[secretFilesDevice]
	if secret["initial.uid"] != "4242" || secret["initial.gid"] != "65532" || secret["initial.mode"] != "0700" {
		t.Fatalf("secret mount used stale identity: %+v", secret)
	}
	if secret["path"] != policy.SecretDirectory {
		t.Fatalf("unexpected secret mount path: %+v", secret)
	}

	stale, err := launchDevices(volumes, launch, live, nil, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := stale[secretFilesDevice]; got["initial.uid"] != "10001" || got["initial.gid"] != "10001" {
		t.Fatalf("live identity should remain the fallback: %+v", got)
	}
}

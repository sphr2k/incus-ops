package management

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

type metricsVolumeNative struct {
	native
	volume api.StorageVolume
}

func (n metricsVolumeNative) GetCustomVolume(context.Context, string, string) (*api.StorageVolume, string, error) {
	return &n.volume, "", nil
}

func TestVerifyLegacyMetricsVolume(t *testing.T) {
	plan := Plan{Owner: uuid.New(), Reconciler: "controller", Broker: "broker"}
	const volumeName = "legacy-metrics-volume"
	for _, tc := range []struct {
		name, role, target, flags string
		owner                     uuid.UUID
		allowed                   bool
	}{
		{"owned reconciler metrics", plan.Reconciler, manifest.IncusMetricsMount, " -incus-metrics", plan.Owner, true},
		{"foreign volume", plan.Reconciler, manifest.IncusMetricsMount, " -incus-metrics", uuid.New(), false},
		{"broker mount", plan.Broker, manifest.IncusMetricsMount, " -incus-metrics", plan.Owner, false},
		{"unexpected target", plan.Reconciler, "/ops-other", " -incus-metrics", plan.Owner, false},
		{"metrics disabled", plan.Reconciler, manifest.IncusMetricsMount, "", plan.Owner, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := journal.Marker{Controller: tc.owner, Source: uuid.New(), Resource: uuid.New(),
				Desired: journal.Digest(strings.Repeat("a", 64))}
			config := marker.Values()
			config["security.shifted"] = "true"
			w := metricsVolumeNative{volume: api.StorageVolume{Name: volumeName, Type: "custom",
				ContentType: "filesystem", StorageVolumePut: api.StorageVolumePut{Config: config}}}
			live := &api.Instance{Name: tc.role, InstancePut: api.InstancePut{
				Config: api.ConfigMap{"oci.entrypoint": incusapi.BootstrapBinary + " reconcile run" + tc.flags},
				Devices: api.DevicesMap{
					volumeName: {"type": "disk", "path": tc.target, "pool": "local", "source": volumeName},
				}}}
			if err := verifyVolumes(t.Context(), w, plan, live); (err == nil) != tc.allowed {
				t.Fatalf("allowed = %t, verification = %v", tc.allowed, err)
			}
		})
	}
}

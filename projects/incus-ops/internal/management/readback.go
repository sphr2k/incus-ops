package management

import (
	"slices"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// RolesReady confirms both owned management roles are running the same image
// and expected configuration, with no remaining handoff worker.
func RolesReady(instances []api.Instance, owner uuid.UUID, identity string) bool {
	if owner == uuid.Nil || !policy.ValidDigest(identity) {
		return false
	}
	images := map[string]string{}
	for _, instance := range instances {
		if instance.Name == workerName {
			return false
		}
		if instance.Config[incusapi.BootstrapOwnerKey] != owner.String() {
			continue
		}

		for _, mode := range []string{"reconcile", "broker"} {
			argv, err := roleArgs(&instance, mode)
			if err != nil {
				continue
			}
			image := instance.Config["volatile.base_image"]
			if instance.StatusCode != api.Running || instance.Config[incusapi.BootstrapIdentityKey] != identity ||
				!policy.ValidDigest(image) || images[mode] != "" || slices.Contains(argv, WorkerFlag) {
				return false
			}
			images[mode] = image
		}
	}
	return images["reconcile"] != "" && images["reconcile"] == images["broker"]
}

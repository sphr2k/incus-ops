package reconcile

import (
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// InstanceRootSource computes the desired root identity recorded by the applier.
// An omitted source leaves the existing root identity unchanged.
func InstanceRootSource(instance manifest.Instance, disk *manifest.ImageSpec) (journal.Digest, error) {
	if disk != nil {
		return digest(struct {
			Project string
			Image   manifest.ImageSpec
		}{instance.Metadata.Project, *disk})
	}
	if instance.Spec.Incus.Source == nil {
		return "", nil
	}
	return digest(instance.Spec.Incus.Source)
}

// PlanAction classifies the pure native mutation required to converge a resource.
type PlanAction string

const (
	PlanNoop   PlanAction = "noop"
	PlanCreate PlanAction = "create"
	PlanUpdate PlanAction = "update"
)

// InstancePlan is the pure, COSI-independent update plan for a native Incus
// instance. Both the runtime applier and external CLI/OpenTofu planners share
// this decision logic. Changes lists always-owned config diffs; an empty After
// marks a removal of an observed override.
type InstancePlan struct {
	Action  PlanAction
	Payload api.InstancePut
	Fields  []ownership.Field
	Changes []ownership.LimitChange
	Changed bool
}

// PlanInstanceConfiguration reads the same stop and native update decisions
// as reconciliation. The projected spec contains the native devices and
// configuration the writer will use after an authorized stop.
func PlanInstanceConfiguration(live api.Instance, desired manifest.InstanceSpec, projected manifest.InstanceFields,
	last []ownership.Field, liveFiles []string, allowPower, launchChanged bool,
) (InstancePlan, bool, error) {
	if err := checkNetworkChange(&live, desired, last, allowPower); err != nil {
		return InstancePlan{}, false, err
	}
	netChanged := networkChanged(&live, desired, last)
	stop, err := planConfigurationStop(&live, desired, last, liveFiles, allowPower, netChanged, launchChanged)
	if err != nil {
		return InstancePlan{}, false, err
	}
	if stop {
		live.StatusCode = api.Stopped
	}
	planned, err := PlanInstanceUpdate(live, projected, last)
	return planned, stop, err
}

// VolumePlan is the pure, COSI-independent create/update plan for a native
// Incus custom storage volume.
type VolumePlan struct {
	Action  PlanAction
	Create  api.StorageVolumesPost
	Update  api.StorageVolumePut
	Fields  []ownership.Field
	Changed bool
}

// PlanInstanceUpdate computes the owned-field diff and safety checks for an
// existing native Incus instance without performing any I/O.
func PlanInstanceUpdate(live api.Instance, spec manifest.InstanceFields, last []ownership.Field) (InstancePlan, error) {
	payload, next, changed, err := ownership.PlanManagedInstance(live, spec, last)
	if err != nil {
		return InstancePlan{}, err
	}
	if changed && (!safeInstanceUpdate(live, payload) || !sameRootPool(live, spec) || removesLocalRoot(live, payload)) {
		return InstancePlan{}, ErrUnsupported
	}
	action := PlanNoop
	if changed {
		action = PlanUpdate
	}
	return InstancePlan{
		Action:  action,
		Payload: payload,
		Fields:  next,
		Changes: ownership.InstanceLimitChanges(live.Config, spec.Config),
		Changed: changed,
	}, nil
}

// PlanVolume computes the pure create or update plan for a native Incus custom
// storage volume without performing any I/O.
func PlanVolume(live *api.StorageVolume, name string, spec manifest.StorageVolumeFields, last []ownership.Field) (VolumePlan, error) {
	if live == nil {
		payload := spec.CreatePayload(name)
		fields := createFields(payload.Config, nil, spec.Description != nil, false)
		return VolumePlan{
			Action:  PlanCreate,
			Create:  payload,
			Fields:  fields,
			Changed: true,
		}, nil
	}
	payload, next, changed, err := ownership.PlanVolume(*live, spec, last)
	if err != nil {
		return VolumePlan{}, err
	}
	if changed && (!safeVolumeSize(live.Config["size"], payload.Config["size"]) ||
		!sameInitialOwnership(live.Config, payload.Config)) {
		return VolumePlan{}, ErrUnsupported
	}
	action := PlanNoop
	if changed {
		action = PlanUpdate
	}
	return VolumePlan{
		Action:  action,
		Update:  payload,
		Fields:  next,
		Changed: changed,
	}, nil
}

func sameInitialOwnership(before, after api.ConfigMap) bool {
	return before["initial.uid"] == after["initial.uid"] &&
		before["initial.gid"] == after["initial.gid"]
}

func removesLocalRoot(live api.Instance, payload api.InstancePut) bool {
	for name, device := range live.Devices {
		if device["type"] == "disk" && device["path"] == "/" {
			next := payload.Devices[name]
			if next["type"] != "disk" || next["path"] != "/" || next["pool"] != device["pool"] {
				return true
			}
		}
	}
	return false
}

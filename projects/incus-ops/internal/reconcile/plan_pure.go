package reconcile

import (
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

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

// VolumePlan is the pure, COSI-independent create/update plan for a native
// Incus custom storage volume.
type VolumePlan struct {
	Action  PlanAction
	Create  api.StorageVolumesPost
	Update  api.StorageVolumePut
	Fields  []ownership.Field
	Changed bool
}

// PlanProject projects a declarative Project manifest into its native Incus put payload.
func PlanProject(project manifest.Project) api.ProjectPut {
	return api.ProjectPut{
		Description: project.Spec.Incus.Description,
		Config:      project.Spec.Incus.Config,
	}
}

// PlanInstanceUpdate computes the owned-field diff and safety checks for an
// existing native Incus instance without performing any I/O.
func PlanInstanceUpdate(live api.Instance, spec manifest.InstanceFields, last []ownership.Field) (InstancePlan, error) {
	payload, next, changed, err := ownership.PlanManagedInstance(live, spec, last)
	if err != nil {
		return InstancePlan{}, err
	}
	if changed && (!safeInstanceUpdate(live, payload) || !sameRootPool(live, spec)) {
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

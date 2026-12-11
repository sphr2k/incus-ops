package management

import (
	"context"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type RoleReader interface {
	GetInstance(context.Context, string) (*api.Instance, string, error)
}

// ObserveRole uses native inventory instead of the deployment's expected
// digest. Config and full instance responses stay inside the reconciler.
func ObserveRole(ctx context.Context, live RoleReader, role, name, project string, owner uuid.UUID, identity string) deploymentstatus.Role {
	instance, _, err := live.GetInstance(ctx, name)
	if err != nil {
		return deploymentstatus.Role{Role: role, Name: name, State: deploymentstatus.Unknown}
	}
	return RoleObservation(instance, role, name, project, owner, identity)
}

// RoleObservation projects a single instance from a fresh native inventory.
func RoleObservation(instance *api.Instance, role, name, project string, owner uuid.UUID, identity string) deploymentstatus.Role {
	result := deploymentstatus.Role{Role: role, Name: name, State: deploymentstatus.Unknown}
	if instance == nil || instance.Name != name ||
		(instance.Project != "" && instance.Project != project) ||
		instance.Type != string(api.InstanceTypeContainer) || instance.Config["image.type"] != "oci" ||
		instance.Config[incusapi.BootstrapOwnerKey] != owner.String() ||
		instance.Config[incusapi.BootstrapIdentityKey] != identity {
		return result
	}
	fingerprint := instance.Config["volatile.base_image"]
	if !policy.ValidDigest(fingerprint) {
		return result
	}
	result.Fingerprint = fingerprint
	result.State = instance.StatusCode.String()
	result.Architecture = instance.Architecture
	result.ObservedAt = time.Now().UTC()
	result.StartedAt = instance.LastUsedAt.UTC()
	return result
}

func HandoffWorkerAbsent(ctx context.Context, live RoleReader) bool {
	_, _, err := live.GetInstance(ctx, workerName)
	return api.StatusErrorCheck(err, http.StatusNotFound)
}

// HandoffSettled reads the durable checkpoint without running maintenance.
func (c Coordinator) HandoffSettled() bool {
	root, err := os.OpenRoot(c.Dir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	plan, err := ReadPlan(root)
	if errors.Is(err, os.ErrNotExist) {
		// Prove the initial bootstrap handoff rather than trusting absence.
		return validBootstrapMarker(root, Plan{Owner: c.Owner, Bootstrap: c.Bootstrap, To: c.Identity}, c.Identity)
	}
	if err != nil || plan.Owner != c.Owner || plan.Bootstrap != c.Bootstrap {
		return false
	}
	if plan.Phase == aborted && plan.From == c.Identity {
		// An aborted plan never fenced. The active roles remain settled.
		return validBootstrapMarker(root, plan, c.Identity)
	}
	return plan.Phase == complete && plan.To == c.Identity && online(root, plan)
}

// HandoffWorkerPresent tests a fresh inventory obtained under the same
// restricted view policy as the two permanent roles.
func HandoffWorkerPresent(instances []api.Instance) bool {
	for _, instance := range instances {
		if instance.Name == workerName {
			return true
		}
	}
	return false
}

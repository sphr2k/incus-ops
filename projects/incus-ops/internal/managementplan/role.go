package managementplan

import (
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// Role is one management role as its single writer expects it: the
// declared instance, the bootstrap owner that created it and the management
// identity it must carry.
type Role struct {
	Name, Project string
	Owner         uuid.UUID
	Identity      string
}

// Ownership classifies a live instance against a Role.
type Ownership int

const (
	// Missing means that no live instance has the role's name.
	Missing Ownership = iota
	// Foreign means that the instance is not this role: another name or
	// project, or another bootstrap owner.
	Foreign
	// Superseded means that the role's owner carries another management
	// identity, as before or after a management handoff.
	Superseded
	// Owned means that the instance is this role with this identity.
	Owned
)

func (o Ownership) String() string {
	switch o {
	case Missing:
		return "missing"
	case Foreign:
		return "foreign"
	case Superseded:
		return "superseded"
	case Owned:
		return "owned"
	default:
		return "unknown"
	}
}

// Classify compares the identity markers of a live instance. It is the one
// identity comparison for a management role: the owner and identity keys
// that bootstrap and every handoff write. The entrypoint, which a handoff
// also rewrites, is compared by Diff.
func (r Role) Classify(live *api.Instance) Ownership {
	switch {
	case live == nil:
		return Missing
	case live.Name != r.Name || (live.Project != "" && live.Project != r.Project) ||
		live.Config[incusapi.BootstrapOwnerKey] != r.Owner.String():
		return Foreign
	case live.Config[incusapi.BootstrapIdentityKey] != r.Identity:
		return Superseded
	default:
		return Owned
	}
}

// Runtime is the running reconciler's decision for one of its own roles.
type Runtime struct {
	Ownership Ownership
	Running   bool
	// Limits are the always-owned overrides that differ from Git. The
	// reconciler repairs them in place; they never identify the role.
	Limits []ownership.LimitChange
}

// Ready reports that the role is this reconciler's own, carries the active
// identity and runs.
func (d Runtime) Ready() bool {
	return d.Ownership == Owned && d.Running
}

// Runtime decides the reconciler's own role against the desired Git
// configuration. Limits are planned only for a ready role.
func (r Role) Runtime(live *api.Instance, desired *map[string]string) Runtime {
	d := Runtime{Ownership: r.Classify(live)}
	d.Running = live != nil && live.StatusCode == api.Running
	if d.Ready() {
		d.Limits = ownership.InstanceLimitChanges(live.Config, desired)
	}
	return d
}

package managementplan

import (
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
)

// Action is the planned change of one management resource.
type Action string

const (
	Create    Action = "create"
	Unchanged Action = "unchanged"
	Update    Action = "update"
	Blocked   Action = "blocked"
)

// Reasons name why a role decision is blocked. They are stable codes.
const (
	ReasonMissing      = "management_role_missing"
	ReasonUnavailable  = "management_role_unavailable"
	ReasonForeign      = "management_role_foreign"
	ReasonUnverified   = "management_release_unverified"
	ReasonHandoff      = "management_handoff_change"
	ReasonFixed        = "management_role_changed"
	ReasonState        = "management_role_state"
	ReasonRoleRenamed  = "management_role_renamed"
	ReasonRoleRemoved  = "management_role_removed"
	recoveryRunbookRef = "docs/runbooks/management-recovery.md"
)

// Decision is the planned change of one management role.
type Decision struct {
	Action  Action
	Reason  string
	Blocker string
	Fields  []incusapi.BootstrapFieldChange
}

// Observation is a read-only observation of one management role.
type Observation struct {
	// Live is the instance, or nil if it is missing or could not be read.
	Live *api.Instance
	// NotFound reports that Incus answered that the instance is missing.
	NotFound bool
}

// Bootstrap decides one management role for a bootstrap review.
//
// authorized reports that the reconciler holds the writer authorization of
// this bootstrap. A role that is missing before authorization is created;
// after it, a missing role is a recovery that bootstrap does not perform,
// because it would create a second writer next to the running reconciler.
// want is the role rendered with the live role's release image, or nil if
// that image has no verifiable non-root user.
func (r Role) Bootstrap(observed Observation, authorized bool, want *Expected) Decision {
	switch {
	case observed.NotFound && !authorized:
		return Decision{Action: Create}
	case observed.NotFound:
		return Decision{Action: Blocked, Reason: ReasonMissing,
			Blocker: "management role is missing after the handoff; bootstrap does not recreate it next to the running reconciler. Recover it with " + recoveryRunbookRef}
	case observed.Live == nil:
		return Decision{Action: Blocked, Reason: ReasonUnavailable, Blocker: "management instance is unavailable"}
	}
	live := observed.Live
	if r.Classify(live) == Foreign {
		return Decision{Action: Blocked, Reason: ReasonForeign, Blocker: "management instance is owned by another writer or is not this role"}
	}
	if want == nil {
		return Decision{Action: Blocked, Reason: ReasonUnverified, Blocker: "the release image of the management role has no verifiable non-root user"}
	}
	var handoff, fixed []incusapi.BootstrapFieldChange
	for _, diff := range Diff(live, *want) {
		switch diff.Class {
		case Handoff:
			handoff = append(handoff, diff.BootstrapFieldChange)
		case Fixed:
			fixed = append(fixed, diff.BootstrapFieldChange)
		}
	}
	switch {
	case len(fixed) != 0:
		return Decision{Action: Blocked, Reason: ReasonFixed, Fields: append(fixed, handoff...),
			Blocker: "management role differs from this bootstrap in fields that neither bootstrap nor a management handoff changes"}
	case len(handoff) != 0:
		return Decision{Action: Blocked, Reason: ReasonHandoff, Fields: handoff,
			Blocker: "management role differs by changes that only the running reconciler's management handoff makes"}
	}
	d := Decision{Action: Unchanged}
	switch live.StatusCode {
	case api.Running:
	case api.Stopped:
		d.Action = Update
		d.Fields = append(d.Fields, incusapi.BootstrapFieldChange{Field: "power", Before: "stopped", After: "running"})
	default:
		return Decision{Action: Blocked, Reason: ReasonState, Blocker: "management instance is neither running nor stopped"}
	}
	for _, limit := range Limits(live, want.Instance.Config) {
		d.Action = Update
		d.Fields = append(d.Fields, limit.BootstrapFieldChange)
	}
	return d
}

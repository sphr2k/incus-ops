package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// ApproveManagementChange is the IncusOps annotation that approves a change
// of the management identity. Its value is the identity being replaced, so
// an approval applies to exactly one change and goes stale afterwards.
const ApproveManagementChange = "incus-ops.io/approve-management-change"

// ManagementChange classifies the management change between the revision a
// reconciler runs and a candidate revision (#426).
type ManagementChange struct {
	// From and To are identities of the current scheme.
	From, To string
	// Fields name the changed authored fields, e.g.
	// "Instance incus-ops-broker: spec.networkRef.name".
	Fields []string
	// Upgrade is a digest change of the shared image and nothing else, the
	// regular release path. It needs no approval.
	Upgrade bool
	// Approved reports an approval annotation for From.
	Approved bool
	// Handoff is nil if a management handoff can execute the change.
	Handoff error
}

// Changed reports a management identity change.
func (c ManagementChange) Changed() bool { return c.From != c.To }

// Err rejects a change that would block the reconciler: an unapproved change
// other than a release upgrade, or any change the handoff cannot execute.
func (c ManagementChange) Err() error {
	if !c.Changed() || c.Upgrade {
		return nil
	}
	fields := "\n  " + strings.Join(c.Fields, "\n  ")
	if c.Handoff != nil {
		return fmt.Errorf("the management identity changes from %s to %s, and a management handoff cannot execute it: %v. "+
			"A handoff changes only the shared image digest, the role network and boot.* or limits.* role config. Changed fields:%s",
			c.From, c.To, c.Handoff, fields)
	}
	if !c.Approved {
		return fmt.Errorf("the management identity changes from %s to %s. The running reconciler hands both roles over to the new settings. "+
			"To approve, set the annotation %s: %q on the IncusOps resource. Changed fields:%s",
			c.From, c.To, ApproveManagementChange, c.From, fields)
	}
	return nil
}

// StaleApproval reports an approval annotation that does not approve the
// current change.
func (c ManagementChange) StaleApproval(set Set) bool {
	value, ok := approval(set)
	return ok && (!c.Changed() || c.Upgrade || value != c.From)
}

func approval(set Set) (string, bool) {
	if set.IncusOps == nil {
		return "", false
	}
	value, ok := set.IncusOps.Metadata.Annotations[ApproveManagementChange]
	return value, ok
}

// ManagementChangeFrom compares this revision's management roles with base,
// the revision the reconciler runs. Both sets must be decoded from manifests.
func (set Set) ManagementChangeFrom(base Set) (ManagementChange, error) {
	if base.IncusOps == nil {
		// Nothing runs yet; bootstrap installs the roles.
		return ManagementChange{}, nil
	}
	if set.IncusOps == nil {
		return ManagementChange{}, errors.New("the revision removes the IncusOps management resource")
	}
	from, err := base.ManagementIdentity()
	if err != nil {
		return ManagementChange{}, fmt.Errorf("base revision: %w", err)
	}
	to, err := set.ManagementIdentity()
	if err != nil {
		return ManagementChange{}, err
	}
	change := ManagementChange{From: from, To: to}
	if !change.Changed() {
		return change, nil
	}
	change.Fields = base.management.changedFields(set.management)
	value, ok := approval(set)
	change.Approved = ok && value == from
	transition, err := set.ManagementTransition(base)
	change.Handoff = err
	if err == nil && transition.ImageChanged {
		change.Upgrade = true
		for name, to := range transition.To {
			change.Upgrade = change.Upgrade && to.Equal(transition.From[name])
		}
	}
	return change, nil
}

// changedFields lists authored leaves that differ between two inputs.
func (input *managementInput) changedFields(next *managementInput) []string {
	before, after := input.leaves(), next.leaves()
	changed := make(map[string]bool)
	for key, value := range before {
		if after[key] != value {
			changed[key] = true
		}
	}
	for key := range after {
		if _, ok := before[key]; !ok {
			changed[key] = true
		}
	}
	return slices.Sorted(maps.Keys(changed))
}

// leaves flattens the input to "<resource>: <path>" keys with JSON values.
func (input *managementInput) leaves() map[string]string {
	out := make(map[string]string)
	add := func(prefix string, spec json.RawMessage) {
		var value any
		if json.Unmarshal(spec, &value) == nil {
			flatten(out, prefix+": spec", value)
		}
	}
	add("IncusOps "+input.IncusOps.Name, input.IncusOps.Spec)
	for _, role := range input.Roles {
		add("Instance "+role.Name, role.Spec)
	}
	for _, network := range input.Networks {
		add("Network "+network.Name, network.Spec)
	}
	for _, provider := range input.Providers {
		add("SecretProvider "+provider.Name, provider.Spec)
	}
	for name, release := range input.Release {
		data, _ := json.Marshal(release)
		var value any
		_ = json.Unmarshal(data, &value)
		flatten(out, "Instance "+name+": image", value)
	}
	return out
}

func flatten(out map[string]string, path string, value any) {
	switch v := value.(type) {
	case map[string]any:
		if len(v) == 0 {
			out[path] = "{}"
		}
		for key, child := range v {
			flatten(out, path+"."+key, child)
		}
	case []any:
		if len(v) == 0 {
			out[path] = "[]"
		}
		for i, child := range v {
			flatten(out, path+"["+strconv.Itoa(i)+"]", child)
		}
	default:
		data, _ := json.Marshal(v)
		out[path] = string(data)
	}
}

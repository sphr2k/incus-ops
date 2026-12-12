package managementplan

import (
	"fmt"
	"slices"
	"strings"
)

// Names are the instance names of the two management roles.
type Names struct {
	Reconciler, Broker string
}

// NameChange is a management role whose instance name changes. Removed
// names the previous instance that no declared role keeps.
type NameChange struct {
	Role     string
	From, To string
	Removed  bool
}

// Changes plans a change of the declared role names. Neither bootstrap nor a
// management handoff renames or removes a management role: the running
// reconciler is the only writer and must not create a second role next to
// itself, and removing a role ends the writer or its broker. The changes are
// plan output only; NameChangeError renders them as the blocker.
func (n Names) Changes(desired Names) []NameChange {
	kept := []string{desired.Reconciler, desired.Broker}
	var changes []NameChange
	for _, role := range []struct{ role, from, to string }{
		{Reconcile, n.Reconciler, desired.Reconciler},
		{Broker, n.Broker, desired.Broker},
	} {
		if role.from == role.to {
			continue
		}
		changes = append(changes, NameChange{Role: role.role, From: role.from, To: role.to,
			Removed: role.from != "" && !slices.Contains(kept, role.from)})
	}
	return changes
}

// RenameError is the blocker of planned name changes.
type RenameError struct {
	Changes []NameChange
}

// NameChangeError returns the blocker of the changes, or nil if there are
// none.
func NameChangeError(changes []NameChange) error {
	if len(changes) == 0 {
		return nil
	}
	return &RenameError{Changes: changes}
}

func (e *RenameError) Error() string {
	parts := make([]string, 0, len(e.Changes))
	for _, change := range e.Changes {
		part := fmt.Sprintf("the %s role is renamed from %s to %s", change.Role, change.From, change.To)
		if change.Removed {
			part += fmt.Sprintf(", which removes instance %s", change.From)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ") + ": neither bootstrap nor a management handoff renames or removes a management role (" +
		e.Reason() + "); keep the names or recover the roles with " + recoveryRunbookRef
}

// Reason is the stable code of the blocker.
func (e *RenameError) Reason() string {
	for _, change := range e.Changes {
		if change.Removed {
			return ReasonRoleRemoved
		}
	}
	return ReasonRoleRenamed
}

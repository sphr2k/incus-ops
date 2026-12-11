package manifest

import (
	"slices"
	"strings"
	"testing"
)

const secondNetwork = `
---
apiVersion: incus-ops.io/v1alpha1
kind: Network
metadata: {name: mgmt-ovn}
spec:
  type: bridge
  project: default
`

func approved(doc, identity string) string {
	return strings.Replace(doc, "metadata: {name: incus-ops}",
		`metadata: {name: incus-ops, annotations: {incus-ops.io/approve-management-change: "`+identity+`"}}`, 1)
}

func changeFrom(t *testing.T, base, next string) ManagementChange {
	t.Helper()
	change, err := decodeManagement(t, next).ManagementChangeFrom(decodeManagement(t, base))
	if err != nil {
		t.Fatal(err)
	}
	return change
}

func TestManagementChangeNeedsApproval(t *testing.T) {
	base := managementRoleManifests(strings.Repeat("a", 64)) + secondNetwork
	from := identityOf(t, decodeManagement(t, base), ManagementIdentityScheme)

	if change := changeFrom(t, base, base); change.Changed() || change.Err() != nil {
		t.Fatalf("unchanged revision: %+v", change)
	}
	// The regular release path needs no approval.
	upgrade := changeFrom(t, base, managementRoleManifests(strings.Repeat("b", 64))+secondNetwork)
	if !upgrade.Changed() || !upgrade.Upgrade || upgrade.Err() != nil {
		t.Fatalf("release upgrade: %+v", upgrade)
	}

	moved := strings.ReplaceAll(base, "networkRef: {kind: Network, name: mgmt-net}", "networkRef: {kind: Network, name: mgmt-ovn}")
	change := changeFrom(t, base, moved)
	err := change.Err()
	if err == nil || change.Upgrade || change.Handoff != nil ||
		!strings.Contains(err.Error(), ApproveManagementChange+`: "`+from+`"`) ||
		!slices.Contains(change.Fields, "Instance incus-ops-broker: spec.networkRef.name") {
		t.Fatalf("unapproved network change: %+v %v", change, err)
	}
	// The approval names the replaced identity and is not part of it.
	ok := changeFrom(t, base, approved(moved, from))
	if ok.To != change.To || !ok.Approved || ok.Err() != nil {
		t.Fatalf("approved network change: %+v %v", ok, ok.Err())
	}
	if stale := changeFrom(t, base, approved(moved, strings.Repeat("0", 64))); stale.Approved || stale.Err() == nil {
		t.Fatal("approval for another identity accepted")
	}
}

func TestManagementChangeTheHandoffCannotExecuteStaysRejected(t *testing.T) {
	base := managementRoleManifests(strings.Repeat("a", 64))
	from := identityOf(t, decodeManagement(t, base), ManagementIdentityScheme)
	next := approved(strings.Replace(base, "directory: tokens", "directory: other", 1), from)
	change := changeFrom(t, base, next)
	err := change.Err()
	if !change.Approved || change.Handoff == nil || err == nil || !strings.Contains(err.Error(), "cannot execute") ||
		!slices.Contains(change.Fields, "SecretProvider doppler: spec.localFile.directory") {
		t.Fatalf("non-executable change: %+v %v", change, err)
	}
}

func TestManagementApprovalAppliesOnlyToTheRevisionThatAddsIt(t *testing.T) {
	base := managementRoleManifests(strings.Repeat("a", 64)) + secondNetwork
	from := identityOf(t, decodeManagement(t, base), ManagementIdentityScheme)
	moved := strings.ReplaceAll(base, "networkRef: {kind: Network, name: mgmt-net}", "networkRef: {kind: Network, name: mgmt-ovn}")

	// An approval without a change would approve the next change in advance.
	early := changeFrom(t, base, approved(base, from))
	if !early.Premature || early.Err() == nil {
		t.Fatalf("premature approval accepted: %+v", early)
	}
	// An approval that the base already carried does not approve this change.
	carried := changeFrom(t, approved(base, from), approved(moved, from))
	if carried.Approved || !carried.Carried || carried.Err() == nil || !strings.Contains(carried.Err().Error(), "already in the base") {
		t.Fatalf("carried approval accepted: %+v %v", carried, carried.Err())
	}
	// A digest upgrade combined with a settings change still needs approval.
	both := strings.ReplaceAll(moved, strings.Repeat("a", 64), strings.Repeat("b", 64))
	if change := changeFrom(t, base, both); change.Upgrade || change.Handoff != nil || change.Err() == nil {
		t.Fatalf("digest plus settings change passed as an upgrade: %+v", change)
	}
	if change := changeFrom(t, base, approved(both, from)); change.Err() != nil {
		t.Fatalf("approved digest plus settings change: %v", change.Err())
	}
	// A digest change on one role cannot be executed by any handoff.
	if set, err := Decode("project", strings.NewReader(approved(strings.Replace(base, strings.Repeat("a", 64), strings.Repeat("b", 64), 1), from))); err == nil {
		if change, err := set.ManagementChangeFrom(decodeManagement(t, base)); err == nil && change.Err() == nil {
			t.Fatalf("one-role digest change accepted: %+v", change)
		}
	}
}

func TestManagementChangeReportsStaleApproval(t *testing.T) {
	base := managementRoleManifests(strings.Repeat("a", 64))
	old := strings.Repeat("0", 64)
	next := decodeManagement(t, approved(base, old))
	change, err := next.ManagementChangeFrom(decodeManagement(t, base))
	if err != nil || change.Changed() || change.Err() != nil || !change.StaleApproval(next) {
		t.Fatalf("stale approval not reported: %+v %v", change, err)
	}
	if _, err := decodeManagement(t, base).ManagementChangeFrom(Set{}); err != nil {
		t.Fatal("bootstrap revision without a base rejected")
	}
}

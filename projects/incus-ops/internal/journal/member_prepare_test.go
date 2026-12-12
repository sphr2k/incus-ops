package journal

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// memberPolicyFixture is a cluster journal with bound workloads app-a on
// node-a, the original member, and app-b on node-b, both applied there.
type memberPolicyFixture struct {
	j       *Journal
	rev     Revision
	members []manifest.MemberEnrollment
	applied map[string]Entry
}

func newMemberPolicyFixture(t *testing.T) memberPolicyFixture {
	t.Helper()
	ctx := t.Context()
	members := []manifest.MemberEnrollment{{Name: "node-a", ID: uuid.New()}, {Name: "node-b", ID: uuid.New()}}
	j, err := InitializeCluster(ctx, filepath.Join(t.TempDir(), "cluster.db"), testBinding, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	set, err := manifest.DecodeCluster("lab", []string{"node-a", "node-b"}, strings.NewReader(
		`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: app-a}, spec: {incus: {type: container}, placement: {member: node-a}}}
---
{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: app-b}, spec: {incus: {type: container}, placement: {member: node-b}}}`))
	if err != nil {
		t.Fatal(err)
	}
	keys := []manifest.Identity{{Kind: manifest.InstanceKind, Project: "lab", Name: "app-a"}, {Kind: manifest.InstanceKind, Project: "lab", Name: "app-b"}}
	rev, err := j.ActivateDesiredSnapshot(ctx, Revision{}, revisionOne, set, keys)
	if err != nil {
		t.Fatal(err)
	}
	f := memberPolicyFixture{j: j, rev: rev, members: members, applied: make(map[string]Entry)}
	for i, key := range keys {
		req := Request{Key: key, Revision: rev, Action: Create, Lifecycle: Persistent, Member: members[i].ID.String(),
			DesiredHash: Hash([]byte("desired " + key.Name)), Postcondition: Hash([]byte("native " + key.Name))}
		intent, err := j.Prepare(ctx, req)
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if err := j.Submit(ctx, key, intent.ID, func(context.Context, Intent) (uuid.UUID, error) { return uuid.New(), nil }); err != nil {
			t.Fatalf("submit: %v", err)
		}
		if err := j.VerifyNativeOnMember(ctx, key, intent.ID, intent.Marker, intent.Postcondition, uuid.NewString(), members[i].ID.String()); err != nil {
			t.Fatalf("verify: %v", err)
		}
		if err := j.Commit(ctx, key, intent.ID); err != nil {
			t.Fatalf("commit: %v", err)
		}
		entry, err := j.Get(ctx, key)
		if err != nil || entry.Applied == nil || entry.Applied.Member != members[i].ID.String() {
			t.Fatalf("%s not applied on its member: %+v, %v", key.Name, entry.Applied, err)
		}
		f.applied[key.Name] = entry
	}
	return f
}

// grant binds TOKEN of name to the secret key.
func (f memberPolicyFixture) grant(name string, key string) policy.Binding {
	projection := policy.Projection{Source: policy.ProviderSource{LocalFile: &policy.LocalSource{Volume: "ops-workload", Directory: "app"}}, Key: strings.ToUpper(key)}
	return policy.Binding{ResourceID: f.applied[name].Applied.Marker.Resource, Project: "lab", Instance: name, Provider: policy.Doppler,
		Env: map[string]string{"TOKEN": projection.Selector()}, Outputs: map[string]policy.Projection{projection.Selector(): projection}}
}

func TestPrepareMemberPolicyGrantsOnlyItsMembersWorkloadsAndKeepsIDsAndGenerations(t *testing.T) {
	f := newMemberPolicyFixture(t)
	ctx := t.Context()
	epoch := uuid.New()
	nodeB := f.members[1].ID
	// app-a is applied on node-a: node-b's broker never receives its grant.
	prepared, err := f.j.PrepareMemberPolicy(ctx, f.rev, nodeB, epoch, []policy.Binding{f.grant("app-a", "a"), f.grant("app-b", "b")})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := policy.DecodeBundle(prepared.Data)
	if err != nil || len(snapshot.Bundle.Bindings) != 1 || snapshot.Bundle.Bindings[0].Instance != "app-b" || prepared.Revision.Generation != 1 ||
		prepared.Revision.Epoch != epoch {
		t.Fatalf("node-b's policy: %+v, %v", snapshot.Bundle, err)
	}
	first := snapshot.Bundle.Bindings[0].ID

	again, err := f.j.PrepareMemberPolicy(ctx, f.rev, nodeB, epoch, []policy.Binding{f.grant("app-b", "b")})
	if err != nil || again.Revision != prepared.Revision {
		t.Fatalf("an unchanged grant changed the policy: %+v, %v", again.Revision, err)
	}
	changed, err := f.j.PrepareMemberPolicy(ctx, f.rev, nodeB, epoch, []policy.Binding{f.grant("app-b", "other")})
	if err != nil || changed.Revision.Generation != 2 {
		t.Fatalf("a changed grant: %+v, %v", changed.Revision, err)
	}
	next, _ := policy.DecodeBundle(changed.Data)
	if next.Bundle.Bindings[0].ID == first {
		t.Fatal("a changed grant kept its binding ID")
	}
	if _, err := f.j.PrepareMemberPolicy(ctx, f.rev, nodeB, uuid.New(), nil); !errors.Is(err, ErrPolicyEpoch) {
		t.Fatalf("another epoch on the same member: %v", err)
	}
	if _, err := f.j.PrepareMemberPolicy(ctx, f.rev, uuid.New(), epoch, nil); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("unenrolled member: %v", err)
	}
	if err := f.j.CheckMemberPolicyCurrent(ctx, nodeB, changed); err != nil {
		t.Fatalf("prepared policy is not node-b's outbox entry: %v", err)
	}
}

func TestMemberPolicyBindingIDsAreUniqueAcrossMembers(t *testing.T) {
	f := newMemberPolicyFixture(t)
	ctx := t.Context()
	nodeA, nodeB := f.members[0].ID, f.members[1].ID
	a, err := f.j.PrepareMemberPolicy(ctx, f.rev, nodeA, uuid.New(), []policy.Binding{f.grant("app-a", "a"), f.grant("app-b", "b")})
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.j.PrepareMemberPolicy(ctx, f.rev, nodeB, uuid.New(), []policy.Binding{f.grant("app-a", "a"), f.grant("app-b", "b")})
	if err != nil {
		t.Fatal(err)
	}
	onA, _ := policy.DecodeBundle(a.Data)
	onB, _ := policy.DecodeBundle(b.Data)
	if len(onA.Bundle.Bindings) != 1 || onA.Bundle.Bindings[0].Instance != "app-a" || len(onB.Bundle.Bindings) != 1 ||
		onB.Bundle.Bindings[0].Instance != "app-b" || onA.Bundle.Bindings[0].ID == onB.Bundle.Bindings[0].ID {
		t.Fatalf("member policies: %+v / %+v", onA.Bundle.Bindings, onB.Bundle.Bindings)
	}
	if _, err := f.j.PrepareMemberPolicy(ctx, f.rev, nodeB, onA.Bundle.Epoch, nil); !errors.Is(err, ErrPolicyEpoch) && !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("node-a's epoch accepted for node-b: %v", err)
	}
}

func TestLaunchAndRefreshClaimsUseThePolicyOfTheInstancesMember(t *testing.T) {
	f := newMemberPolicyFixture(t)
	ctx := t.Context()
	nodeB := f.members[1].ID
	grant := f.grant("app-b", "b")
	grant.RefreshInterval = 600_000_000_000
	prepared, err := f.j.PrepareMemberPolicy(ctx, f.rev, nodeB, uuid.New(), []policy.Binding{grant})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, _ := policy.DecodeBundle(prepared.Data)
	binding := snapshot.Bundle.Bindings[0]
	launch := Launch{ResourceID: binding.ResourceID, BindingID: binding.ID, Generation: prepared.Revision.Generation,
		Contract: Hash([]byte("contract")), Origin: Hash([]byte("origin"))}
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: "app-b"}
	if err := f.j.RecordLaunch(ctx, key, f.rev, prepared.Revision, launch); err != nil {
		t.Fatalf("node-b's grant did not record node-b's launch: %v", err)
	}
	claim, err := f.j.PrepareRefreshClaim(ctx, f.rev, binding.ID, prepared.Revision, uuid.New(), uuid.New(), uuid.New(), policy.ActivationRestart)
	if err != nil {
		t.Fatalf("refresh claim of node-b's binding: %v", err)
	}
	// The original member's broker preparing its own policy keeps
	// node-b's claim.
	if _, err := f.j.PrepareMemberPolicy(ctx, f.rev, f.members[0].ID, uuid.New(), []policy.Binding{f.grant("app-a", "a")}); err != nil {
		t.Fatal(err)
	}
	if consumed, err := f.j.ConsumeRefreshClaim(ctx, f.rev, binding.ID, claim); err != nil || !consumed {
		t.Fatalf("node-b's claim did not survive another member's policy: %v", err)
	}
	// A launch of app-a can never be recorded against node-b's policy.
	other := f.grant("app-a", "a")
	other.ID = binding.ID
	launchA := Launch{ResourceID: other.ResourceID, BindingID: binding.ID, Generation: 1, Contract: Hash([]byte("c")), Origin: Hash([]byte("o"))}
	if err := f.j.RecordLaunch(ctx, manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: "app-a"}, f.rev, prepared.Revision, launchA); err == nil {
		t.Fatal("node-a's instance recorded a launch of node-b's grant")
	}
}

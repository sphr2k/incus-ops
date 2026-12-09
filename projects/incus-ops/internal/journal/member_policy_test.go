package journal

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestMemberPolicyPersistsAndRejectsSharedEpoch(t *testing.T) {
	ctx := t.Context()
	members := []manifest.MemberEnrollment{{Name: "node-a", ID: uuid.New()}, {Name: "node-b", ID: uuid.New()}}
	path := filepath.Join(t.TempDir(), "journal")
	j, err := InitializeCluster(ctx, path, testBinding, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	set, err := manifest.DecodeCluster("lab", []string{"node-a", "node-b"}, strings.NewReader(`{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: data}, spec: {pool: local, placement: {member: node-a}}}`))
	if err != nil {
		t.Fatal(err)
	}
	rev, err := j.ActivateDesiredSnapshot(ctx, Revision{}, revisionOne, set, nil)
	if err != nil {
		t.Fatal(err)
	}
	bundle := policy.Bundle{Version: policy.Version, Epoch: uuid.New(), Generation: 2, Bindings: []policy.Binding{}}
	data, policyRev, err := bundle.Encode()
	if err != nil {
		t.Fatal(err)
	}
	pub := PolicyPublication{Source: rev, Revision: policyRev, Data: data}
	if err := j.StageMemberPolicy(ctx, members[0].ID, pub); err != nil {
		t.Fatal(err)
	}
	if err := j.StageMemberPolicy(ctx, members[1].ID, pub); !errors.Is(err, ErrWrongJournal) {
		t.Fatalf("shared epoch: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenCluster(ctx, path, testBinding, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	got, err := reopened.MemberPolicy(ctx, members[0].ID)
	if err != nil || got.Revision != pub.Revision || string(got.Data) != string(pub.Data) {
		t.Fatalf("publication lost: %v", err)
	}
	got, err = reopened.MemberPolicy(ctx, members[1].ID)
	if err != nil || got.Revision.Valid() {
		t.Fatalf("rejected publication persisted: %v", err)
	}
	calls := 0
	publish := func(_ context.Context, member uuid.UUID, stored PolicyPublication) error {
		calls++
		if member != members[0].ID || stored.Revision != pub.Revision || string(stored.Data) != string(pub.Data) {
			t.Fatalf("unexpected dispatch: %v", member)
		}
		stored.Data[0] = '!'
		return nil
	}
	expected := pub
	expected.Data = []byte("not the staged bytes")
	if err := reopened.PublishMemberPolicy(ctx, members[0].ID, expected, publish); err != nil {
		t.Fatal(err)
	}
	if err := reopened.PublishMemberPolicy(ctx, members[1].ID, pub, publish); !errors.Is(err, ErrStale) {
		t.Fatalf("foreign publication: %v", err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	done := make(chan error, 1)
	go func() {
		done <- reopened.PublishMemberPolicy(ctx, members[0].ID, pub, func(context.Context, uuid.UUID, PolicyPublication) error {
			close(started)
			<-release
			return nil
		})
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("publish did not start: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("publish did not start")
	}
	sibling := make(chan error, 1)
	go func() {
		bundle.Epoch = uuid.New()
		data, revision, err := bundle.Encode()
		if err == nil {
			err = reopened.StageMemberPolicy(ctx, members[1].ID, PolicyPublication{Source: rev, Revision: revision, Data: data})
		}
		sibling <- err
	}()
	select {
	case err := <-sibling:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked broker held the global journal lock")
	}
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.ActivateDesiredSnapshot(ctx, rev, revisionTwo, set, nil); err != nil {
		t.Fatal(err)
	}
	if err := reopened.PublishMemberPolicy(ctx, members[0].ID, pub, publish); !errors.Is(err, ErrStale) {
		t.Fatalf("retired publication: %v", err)
	}
	got, err = reopened.MemberPolicy(ctx, members[0].ID)
	if err != nil || calls != 1 || string(got.Data) != string(pub.Data) {
		t.Fatalf("publication was mutated or sent again: %v", err)
	}

}

func TestMemberPolicyRejectsRemovedInstanceWithAppliedOwnership(t *testing.T) {
	ctx := t.Context()
	member := manifest.MemberEnrollment{Name: "node-a", ID: uuid.New()}
	j, err := InitializeCluster(ctx, filepath.Join(t.TempDir(), "journal"), testBinding, []manifest.MemberEnrollment{member})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	const volume = `{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: data}, spec: {pool: local, placement: {member: node-a}}}`
	const instance = `{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: demo-app}, spec: {incus: {type: container}, placement: {member: node-a}}}`
	before, err := manifest.DecodeCluster("sandbox", []string{member.Name}, strings.NewReader(volume), strings.NewReader(instance))
	if err != nil {
		t.Fatal(err)
	}
	rev, err := j.ActivateDesiredSnapshot(ctx, Revision{}, revisionOne, before, []manifest.Identity{testKey})
	if err != nil {
		t.Fatal(err)
	}
	req := request(rev, Create)
	req.Member = member.ID.String()
	intent := prepare(t, j, req)
	if err := j.Submit(ctx, testKey, intent.ID, func(context.Context, Intent) (uuid.UUID, error) { return operationID, nil }); err != nil {
		t.Fatal(err)
	}
	if err := j.VerifyNativeOnMember(ctx, testKey, intent.ID, intent.Marker, intent.Postcondition, uuid.NewString(), req.Member); err != nil {
		t.Fatal(err)
	}
	if err := j.Commit(ctx, testKey, intent.ID); err != nil {
		t.Fatal(err)
	}
	data, policyRev, err := (policy.Bundle{Version: policy.Version, Epoch: uuid.New(), Generation: 1, Bindings: []policy.Binding{{ID: "b-" + strings.Repeat("a", 32), ResourceID: intent.Marker.Resource, Project: testKey.Project, Instance: testKey.Name, Provider: policy.Doppler, Env: map[string]string{"VALUE": "FIXTURE"}}}}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	pub := PolicyPublication{Source: rev, Revision: policyRev, Data: data}
	if err := j.StageMemberPolicy(ctx, member.ID, pub); err != nil {
		t.Fatal(err)
	}
	after, err := manifest.DecodeCluster("sandbox", []string{member.Name}, strings.NewReader(volume))
	if err != nil {
		t.Fatal(err)
	}
	pub.Source, err = j.ActivateDesiredSnapshot(ctx, rev, revisionTwo, after, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.StageMemberPolicy(ctx, member.ID, pub); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("removed instance still admitted a policy: %v", err)
	}
}

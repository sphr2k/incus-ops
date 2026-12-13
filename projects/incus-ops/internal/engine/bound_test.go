//go:build linux || darwin

package engine

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestBoundLaunchRequiresExactFreshAcknowledgment(t *testing.T) {
	ctx := t.Context()
	journalStore := newPolicyJournal(t)
	epoch := uuid.New()
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "workload"}
	revision, err := journalStore.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1,
		[]manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	before := ownedPolicyGrant(t, journalStore, revision, key)
	prepared, err := journalStore.PreparePolicy(ctx, revision, epoch, []policy.Binding{before})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := policy.DecodeBundle(prepared.Data)
	if err != nil || len(snapshot.Bundle.Bindings) != 1 {
		t.Fatal("fixture did not prepare a binding")
	}
	bindingID := snapshot.Bundle.Bindings[0].ID
	session := uuid.New()
	hub := brokercontrol.NewStatusHub(session)
	client := startTestBrokerControl(t, testControlDir(t), testBrokerControl{hub: hub})
	queue := workQueue{store: journalStore, launch: &boundLauncher{rpc: client, epoch: epoch}}
	writeAck := func(ack policy.Ack) {
		hub.Publish(session, ack.Revision, ack, policy.RefreshReport{}, nil, ack.RefreshedAt)
	}
	bound := node{key: key, binding: &manifest.InstanceBinding{
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "FIXTURE_KEY"},
	}}
	if _, _, err := queue.readyGrant(ctx, queue.launch, bound, revision); !errors.Is(err, errBinding) {
		t.Fatal("launch allowed without an acknowledgment")
	}
	ack := policy.Ack{Version: policy.Version, Revision: prepared.Revision, Ready: []string{bindingID}, RefreshedAt: time.Now()}
	stale := ack
	stale.RefreshedAt = time.Now().Add(-brokerAckMaxAge - time.Second)
	equivocated := ack
	equivocated.Hash = strings.Repeat("b", 64)
	missing := ack
	missing.Ready = []string{}
	for _, bad := range []policy.Ack{stale, equivocated, missing} {
		writeAck(bad)
		if _, _, err := queue.readyGrant(ctx, queue.launch, bound, revision); !errors.Is(err, errBinding) {
			t.Fatal("launch allowed with the wrong acknowledgment")
		}
	}
	writeAck(ack)
	grant, gotRevision, err := queue.readyGrant(ctx, queue.launch, bound, revision)
	if err != nil || grant.ID != bindingID || gotRevision != prepared.Revision {
		t.Fatal("launch refused despite exact broker acknowledgment")
	}
	bound.binding.Env["APP_KEY"] = "REPLACED_KEY"
	if _, _, err := queue.readyGrant(ctx, queue.launch, bound, revision); !errors.Is(err, errBinding) {
		t.Fatal("launch allowed with an acknowledged obsolete mapping")
	}
}

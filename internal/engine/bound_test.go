//go:build linux || darwin

package engine

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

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
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	queue := workQueue{store: journalStore, launch: &boundLauncher{ack: root, epoch: epoch}}
	bound := node{key: key, binding: &manifest.SecretBinding{Spec: manifest.SecretBindingSpec{
		Provider: policy.Doppler, Env: []manifest.SecretRef{{Name: "APP_KEY", Key: "FIXTURE_KEY"}},
	}}}
	if _, _, err := queue.readyGrant(ctx, bound, revision); !errors.Is(err, errBinding) {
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
		writeFixtureAck(t, root, bad)
		if _, _, err := queue.readyGrant(ctx, bound, revision); !errors.Is(err, errBinding) {
			t.Fatal("launch allowed with the wrong acknowledgment")
		}
	}
	writeFixtureAck(t, root, ack)
	grant, gotRevision, err := queue.readyGrant(ctx, bound, revision)
	if err != nil || grant.ID != bindingID || gotRevision != prepared.Revision {
		t.Fatal("launch refused despite exact broker acknowledgment")
	}
	bound.binding.Spec.Env[0].Key = "REPLACED_KEY"
	if _, _, err := queue.readyGrant(ctx, bound, revision); !errors.Is(err, errBinding) {
		t.Fatal("launch allowed with an acknowledged obsolete mapping")
	}
}

func writeFixtureAck(t *testing.T, root *os.Root, ack policy.Ack) {
	t.Helper()
	data, err := json.Marshal(ack)
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.WriteFile(root, policy.AckFile, data, 0644); err != nil {
		t.Fatal(err)
	}
}

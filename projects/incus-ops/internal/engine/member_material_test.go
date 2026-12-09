package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type fakeMemberMaterialTransport struct {
	offline map[uuid.UUID]bool
	pushed  map[uuid.UUID]brokercontrol.MaterialBundle
}

func (f *fakeMemberMaterialTransport) PushMaterial(_ context.Context, member uuid.UUID, bundle brokercontrol.MaterialBundle) error {
	if f.offline[member] {
		return errors.New("member broker unreachable")
	}
	if f.pushed == nil {
		f.pushed = make(map[uuid.UUID]brokercontrol.MaterialBundle)
	}
	f.pushed[member] = bundle
	return nil
}

func (f *fakeMemberMaterialTransport) ConfirmMaterial(
	_ context.Context,
	member uuid.UUID,
	expected policy.Revision,
	session uuid.UUID,
	binding string,
	incarnation uuid.UUID,
	generation string,
	_ time.Duration,
) (brokercontrol.MaterialReadiness, error) {
	if f.offline[member] {
		return brokercontrol.MaterialReadiness{}, errors.New("member broker unreachable")
	}
	b, ok := f.pushed[member]
	if !ok || b.Revision != expected || b.Session != session || b.Binding != binding || b.Incarnation != incarnation || b.MaterialGeneration != generation {
		return brokercontrol.MaterialReadiness{}, brokercontrol.ErrInvalidMaterial
	}
	return brokercontrol.MaterialReadiness{
		Incarnation:        b.Incarnation,
		MaterialRevision:   b.MaterialRevision,
		MaterialGeneration: b.MaterialGeneration,
		IssuedAt:           b.IssuedAt,
		FreshUntil:         b.FreshUntil,
		Ready:              time.Now().Before(b.FreshUntil),
	}, nil
}

func TestPublishMemberMaterialsIndependentProgressAndDispatchFence(t *testing.T) {
	ctx := t.Context()
	memberA, memberB := uuid.New(), uuid.New()
	epochA, epochB := uuid.New(), uuid.New()
	sessionA, sessionB := uuid.New(), uuid.New()
	incA, incB := uuid.New(), uuid.New()
	const bindingIDA = "b-0123456789abcdef0123456789abcdef"
	const bindingIDB = "b-fedcba9876543210fedcba9876543210"

	journalPath := filepath.Join(t.TempDir(), "journal.db")
	store, err := journal.InitializeCluster(
		ctx, journalPath,
		journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()},
		[]manifest.MemberEnrollment{{Name: "node-a", ID: memberA}, {Name: "node-b", ID: memberB}},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	set, err := manifest.DecodeCluster("lab", []string{"node-a", "node-b"}, strings.NewReader(`{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: data}, spec: {pool: local, placement: {member: node-a}}}`))
	if err != nil {
		t.Fatal(err)
	}
	rev, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), set, nil)
	if err != nil {
		t.Fatal(err)
	}
	dataA, policyRevA, err := (policy.Bundle{
		Version: policy.Version, Epoch: epochA, Generation: 1,
		Bindings: []policy.Binding{},
	}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	pubA := journal.PolicyPublication{Source: rev, Revision: policyRevA, Data: dataA}
	if err := store.StageMemberPolicy(ctx, memberA, pubA); err != nil {
		t.Fatal(err)
	}
	dataB, policyRevB, err := (policy.Bundle{
		Version: policy.Version, Epoch: epochB, Generation: 1,
		Bindings: []policy.Binding{},
	}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	pubB := journal.PolicyPublication{Source: rev, Revision: policyRevB, Data: dataB}
	if err := store.StageMemberPolicy(ctx, memberB, pubB); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	secretA := "synthetic-member-a-secret"
	secretB := "synthetic-member-b-secret"
	transport := &fakeMemberMaterialTransport{offline: map[uuid.UUID]bool{memberA: true}}

	bundles := map[uuid.UUID]brokercontrol.MaterialBundle{
		memberA: {
			Revision: pubA.Revision, Session: sessionA, Binding: bindingIDA, Incarnation: incA,
			MaterialRevision: 1, MaterialGeneration: "gen-a-1", IssuedAt: now.Add(-time.Second), FreshUntil: now.Add(10 * time.Minute),
			Env: map[string]string{"TOKEN": secretA},
		},
		memberB: {
			Revision: pubB.Revision, Session: sessionB, Binding: bindingIDB, Incarnation: incB,
			MaterialRevision: 1, MaterialGeneration: "gen-b-1", IssuedAt: now.Add(-time.Second), FreshUntil: now.Add(10 * time.Minute),
			Env: map[string]string{"TOKEN": secretB},
		},
	}

	// Member A is offline; healthy Member B progresses independently.
	results, err := publishMemberMaterials(ctx, store, transport, bundles)
	if err != nil {
		t.Fatal(err)
	}
	if results[memberA].Err == nil {
		t.Fatal("offline member A unexpectedly succeeded")
	}
	if results[memberB].Err != nil || !results[memberB].Readiness.Ready {
		t.Fatalf("healthy member B failed to progress: %+v", results[memberB])
	}

	// Dispatch fence: Member B is authorized for new dispatch; offline Member A fails closed.
	if _, err := requireMemberMaterialReady(ctx, store, transport, memberB, pubB, sessionB, bindingIDB, incB, "gen-b-1"); err != nil {
		t.Fatalf("dispatch fence rejected ready member B: %v", err)
	}
	if _, err := requireMemberMaterialReady(ctx, store, transport, memberA, pubA, sessionA, bindingIDA, incA, "gen-a-1"); err == nil {
		t.Fatal("dispatch fence allowed new dispatch during control-plane outage on member A")
	}

	// Journal file on disk must never contain secret bytes.
	journalBytes, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{secretA, secretB} {
		if bytes.Contains(journalBytes, []byte(secret)) {
			t.Fatalf("secret leaked into durable journal: %s", secret)
		}
	}
}

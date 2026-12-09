package engine

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type testMemberPolicyTransport struct {
	apply func(uuid.UUID, []byte, policy.Revision) error
	read  func(uuid.UUID, policy.Revision) (policy.Ack, error)
}

func (t testMemberPolicyTransport) ApplyPolicy(_ context.Context, id uuid.UUID, data []byte, rev policy.Revision) error {
	return t.apply(id, data, rev)
}
func (t testMemberPolicyTransport) ReadAck(_ context.Context, id uuid.UUID, rev policy.Revision, _ time.Duration) (policy.Ack, error) {
	return t.read(id, rev)
}

func TestPublishMemberPolicyUsesStoredBytesAndRequiresSuccessfulSend(t *testing.T) {
	ctx := t.Context()
	member := uuid.MustParse("10000000-0000-4000-8000-000000000001")
	sibling := uuid.MustParse("20000000-0000-4000-8000-000000000002")
	store, err := journal.InitializeCluster(ctx, filepath.Join(t.TempDir(), "journal"), journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}, []manifest.MemberEnrollment{{Name: "node-a", ID: member}, {Name: "node-b", ID: sibling}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	set, err := manifest.DecodeCluster("lab", []string{"node-a"}, strings.NewReader(`{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: data}, spec: {pool: local, placement: {member: node-a}}}`))
	if err != nil {
		t.Fatal(err)
	}
	rev, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), set, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, policyRev, err := (policy.Bundle{Version: policy.Version, Epoch: uuid.New(), Generation: 1, Bindings: []policy.Binding{}}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	pub := journal.PolicyPublication{Source: rev, Revision: policyRev, Data: data}
	if err := store.StageMemberPolicy(ctx, member, pub); err != nil {
		t.Fatal(err)
	}
	pub.Data = nil
	rejected := errors.New("offline broker")
	var sendErr error
	sends, reads := 0, 0
	transport := testMemberPolicyTransport{
		apply: func(id uuid.UUID, got []byte, r policy.Revision) error {
			sends++
			if id != member || r != policyRev || string(got) != string(data) {
				t.Fatal("wrong member or bytes")
			}
			return sendErr
		},
		read: func(id uuid.UUID, r policy.Revision) (policy.Ack, error) {
			reads++
			if id != member || r != policyRev {
				t.Fatal("wrong ACK target")
			}
			return policy.Ack{Version: policy.Version, Revision: r, Ready: []string{}, RefreshedAt: time.Now()}, nil
		},
	}
	sendErr = rejected
	if _, err := publishMemberPolicy(ctx, store, transport, member, pub); !errors.Is(err, rejected) || reads != 0 {
		t.Fatalf("failed send requested ACK: %v", err)
	}
	sendErr = nil
	if ack, err := publishMemberPolicy(ctx, store, transport, member, pub); err != nil || ack.Revision != policyRev {
		t.Fatalf("successful publish: %v", err)
	}
	if sends != 2 || reads != 1 {
		t.Fatalf("unexpected calls: %d / %d", sends, reads)
	}
	siblingData, siblingRev, err := (policy.Bundle{Version: policy.Version, Epoch: uuid.New(), Generation: 1, Bindings: []policy.Binding{}}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	siblingPub := journal.PolicyPublication{Source: rev, Revision: siblingRev, Data: siblingData}
	if err := store.StageMemberPolicy(ctx, sibling, siblingPub); err != nil {
		t.Fatal(err)
	}
	batch := testMemberPolicyTransport{
		apply: func(id uuid.UUID, got []byte, r policy.Revision) error {
			if id == member {
				return rejected
			}
			if id != sibling || r != siblingRev || string(got) != string(siblingData) {
				t.Error("wrong sibling publication")
			}
			return nil
		},
		read: func(id uuid.UUID, r policy.Revision) (policy.Ack, error) {
			if id != sibling || r != siblingRev {
				t.Error("wrong sibling ACK")
			}
			return policy.Ack{Version: policy.Version, Revision: r, Ready: []string{}, RefreshedAt: time.Now()}, nil
		},
	}
	siblingReady := make(chan struct{})
	originalApply := batch.apply
	batch.apply = func(id uuid.UUID, data []byte, rev policy.Revision) error {
		if id == member {
			select {
			case <-siblingReady:
			case <-time.After(5 * time.Second):
				return errors.New("healthy broker blocked behind slow member")
			}
		}
		return originalApply(id, data, rev)
	}
	originalRead := batch.read
	batch.read = func(id uuid.UUID, rev policy.Revision) (policy.Ack, error) {
		ack, err := originalRead(id, rev)
		if id == sibling && err == nil {
			close(siblingReady)
		}
		return ack, err
	}
	results, err := publishMemberPolicies(ctx, store, batch)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(results[member].Err, rejected) || results[member].Ack.Revision.Valid() || results[sibling].Err != nil || results[sibling].Ack.Revision != siblingRev {
		t.Fatalf("member failure was not isolated: %+v", results)
	}
	transport.read = func(_ uuid.UUID, r policy.Revision) (policy.Ack, error) {
		_, err := store.ActivateDesiredSnapshot(ctx, rev, strings.Repeat("b", 40), set, nil)
		if err != nil {
			t.Fatal(err)
		}
		return policy.Ack{Version: policy.Version, Revision: r, Ready: []string{}, RefreshedAt: time.Now()}, nil
	}
	if ack, err := publishMemberPolicy(ctx, store, transport, member, pub); !errors.Is(err, journal.ErrStale) || ack.Revision.Valid() {
		t.Fatalf("accepted ACK after source advanced: %v", err)
	}
	results, err = publishMemberPolicies(ctx, store, batch)
	if err != nil || len(results) != 0 {
		t.Fatalf("retired policies appeared in active outbox: %v", err)
	}

}

func TestDiscardStaleMemberResults(t *testing.T) {
	first, second, expired := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()
	rev := policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("a", 64)}
	from := journal.Revision{Commit: strings.Repeat("a", 40), Generation: 1}
	sent := journal.PolicyPublication{Source: from, Revision: rev}
	results := map[uuid.UUID]memberPolicyResult{first: {Ack: policy.Ack{Version: policy.Version, Revision: rev, Ready: []string{}, RefreshedAt: now}}, second: {Ack: policy.Ack{Version: policy.Version, Revision: rev, Ready: []string{}, RefreshedAt: now}}}
	results[expired] = memberPolicyResult{Ack: policy.Ack{Version: policy.Version, Revision: rev, Ready: []string{}, RefreshedAt: now.Add(-2 * brokerAckMaxAge)}}
	changed := sent
	changed.Revision.Generation++
	discardStaleMemberResults(results, map[uuid.UUID]journal.PolicyPublication{first: sent, second: sent, expired: sent}, map[uuid.UUID]journal.PolicyPublication{first: sent, second: changed, expired: sent}, now)
	if results[expired].Err == nil || results[expired].Ack.Revision.Valid() {
		t.Fatal("expired ACK was returned")
	}
	if results[first].Err != nil || results[first].Ack.Revision != rev || !errors.Is(results[second].Err, journal.ErrStale) || results[second].Ack.Revision.Valid() {
		t.Fatalf("unexpected results: %+v", results)
	}
}

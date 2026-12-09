package engine

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type memberMaterialTransport interface {
	PushMaterial(context.Context, uuid.UUID, brokercontrol.MaterialBundle) error
	ConfirmMaterial(context.Context, uuid.UUID, policy.Revision, uuid.UUID, string, uuid.UUID, string, time.Duration) (brokercontrol.MaterialReadiness, error)
}

var _ memberMaterialTransport = (*brokercontrol.MemberClients)(nil)

// memberMaterialResult captures metadata-only outcome for one member material
// publication. Secret bytes are never stored in journal, status, or results.
type memberMaterialResult struct {
	Readiness brokercontrol.MaterialReadiness
	Err       error
}

// publishMemberMaterial pushes an authorized workload material bundle to one
// enrolled member broker, independently verifies live material readiness, and
// re-checks the durable journal fence so stale publications cannot become ready.
func publishMemberMaterial(
	ctx context.Context,
	store *journal.Journal,
	transport memberMaterialTransport,
	member uuid.UUID,
	expected journal.PolicyPublication,
	bundle brokercontrol.MaterialBundle,
) (brokercontrol.MaterialReadiness, error) {
	if err := store.CheckMemberPolicyCurrent(ctx, member, expected); err != nil {
		return brokercontrol.MaterialReadiness{}, err
	}
	if bundle.Revision != expected.Revision {
		return brokercontrol.MaterialReadiness{}, brokercontrol.ErrInvalidMaterial
	}
	if err := transport.PushMaterial(ctx, member, bundle); err != nil {
		return brokercontrol.MaterialReadiness{}, err
	}
	readiness, err := transport.ConfirmMaterial(
		ctx, member, expected.Revision, bundle.Session, bundle.Binding, bundle.Incarnation, bundle.MaterialGeneration, brokerAckMaxAge,
	)
	if err != nil {
		return brokercontrol.MaterialReadiness{}, err
	}
	if err := store.CheckMemberPolicyCurrent(ctx, member, expected); err != nil {
		return brokercontrol.MaterialReadiness{}, err
	}
	return readiness, nil
}

// publishMemberMaterials pushes material bundles per enrolled member
// independently so an offline or failing member never blocks healthy members.
func publishMemberMaterials(
	ctx context.Context,
	store *journal.Journal,
	transport memberMaterialTransport,
	bundles map[uuid.UUID]brokercontrol.MaterialBundle,
) (map[uuid.UUID]memberMaterialResult, error) {
	publications, err := store.ActiveMemberPolicies(ctx)
	if err != nil {
		return nil, err
	}
	results := make(map[uuid.UUID]memberMaterialResult, len(bundles))
	var workers sync.WaitGroup
	var mu sync.Mutex
	slots := make(chan struct{}, 4)
	for _, member := range slices.SortedFunc(maps.Keys(bundles), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }) {
		expected, ok := publications[member]
		if !ok {
			mu.Lock()
			results[member] = memberMaterialResult{Err: journal.ErrStale}
			mu.Unlock()
			continue
		}
		bundle := bundles[member]
		select {
		case <-ctx.Done():
			mu.Lock()
			results[member] = memberMaterialResult{Err: ctx.Err()}
			mu.Unlock()
		case slots <- struct{}{}:
			workers.Go(func() {
				defer func() { <-slots }()
				attempt, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				readiness, err := publishMemberMaterial(attempt, store, transport, member, expected, bundle)
				mu.Lock()
				results[member] = memberMaterialResult{Readiness: readiness, Err: err}
				mu.Unlock()
			})
		}
	}
	workers.Wait()
	current, err := store.ActiveMemberPolicies(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	for member, res := range results {
		if res.Err != nil {
			continue
		}
		latest, ok := current[member]
		sent := publications[member]
		if !ok || latest.Source != sent.Source || latest.Revision != sent.Revision {
			results[member] = memberMaterialResult{Err: journal.ErrStale}
		} else if !res.Readiness.Ready || !now.Before(res.Readiness.FreshUntil) {
			results[member] = memberMaterialResult{Err: brokercontrol.ErrInvalidMaterial}
		}
	}
	return results, nil
}

// requireMemberMaterialReady is the native dispatch fence: a new start,
// Restart, or Live materialization requires fresh, matching policy and
// material readiness on the target member's live broker session.
func requireMemberMaterialReady(
	ctx context.Context,
	store *journal.Journal,
	transport memberMaterialTransport,
	member uuid.UUID,
	expected journal.PolicyPublication,
	session uuid.UUID,
	binding string,
	incarnation uuid.UUID,
	generation string,
) (brokercontrol.MaterialReadiness, error) {
	if err := store.CheckMemberPolicyCurrent(ctx, member, expected); err != nil {
		return brokercontrol.MaterialReadiness{}, err
	}
	readiness, err := transport.ConfirmMaterial(ctx, member, expected.Revision, session, binding, incarnation, generation, brokerAckMaxAge)
	if err != nil {
		return brokercontrol.MaterialReadiness{}, err
	}
	if err := store.CheckMemberPolicyCurrent(ctx, member, expected); err != nil {
		return brokercontrol.MaterialReadiness{}, err
	}
	return readiness, nil
}

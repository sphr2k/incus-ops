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

type memberPolicyTransport interface {
	ApplyPolicy(context.Context, uuid.UUID, []byte, policy.Revision) error
	ReadAck(context.Context, uuid.UUID, policy.Revision, time.Duration) (policy.Ack, error)
}

var _ memberPolicyTransport = (*brokercontrol.MemberClients)(nil)

// publishMemberPolicy sends the durable member outbox entry and samples its
// live acknowledgment. Callers must still fence subsequent native operations.
func publishMemberPolicy(ctx context.Context, store *journal.Journal, transport memberPolicyTransport, member uuid.UUID, expected journal.PolicyPublication) (policy.Ack, error) {
	if err := store.PublishMemberPolicy(ctx, member, expected, func(ctx context.Context, member uuid.UUID, stored journal.PolicyPublication) error {
		return transport.ApplyPolicy(ctx, member, stored.Data, stored.Revision)
	}); err != nil {
		return policy.Ack{}, err
	}
	ack, err := transport.ReadAck(ctx, member, expected.Revision, brokerAckMaxAge)
	if err != nil {
		return policy.Ack{}, err
	}
	if err := store.CheckMemberPolicyCurrent(ctx, member, expected); err != nil {
		return policy.Ack{}, err
	}
	return ack, nil
}

// memberPolicyResult describes one publication attempt. A failed member has
// no acknowledgment and does not prevent attempts for the other members.
type memberPolicyResult struct {
	Ack policy.Ack
	Err error
}

func publishMemberPolicies(ctx context.Context, store *journal.Journal, transport memberPolicyTransport) (map[uuid.UUID]memberPolicyResult, error) {
	publications, err := store.ActiveMemberPolicies(ctx)
	if err != nil {
		return nil, err
	}
	results := make(map[uuid.UUID]memberPolicyResult, len(publications))
	var workers sync.WaitGroup
	var mu sync.Mutex
	slots := make(chan struct{}, 4)
	for _, member := range slices.SortedFunc(maps.Keys(publications), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }) {
		select {
		case <-ctx.Done():
			mu.Lock()
			results[member] = memberPolicyResult{Err: ctx.Err()}
			mu.Unlock()
		case slots <- struct{}{}:
			workers.Go(func() {
				defer func() { <-slots }()
				attempt, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				ack, err := publishMemberPolicy(attempt, store, transport, member, publications[member])
				mu.Lock()
				results[member] = memberPolicyResult{Ack: ack, Err: err}
				mu.Unlock()
			})
		}
	}
	workers.Wait()
	// Read one consistent journal view: an early ACK can outlive its source
	// while the batch is still waiting for a different member.
	current, err := store.ActiveMemberPolicies(ctx)
	if err != nil {
		return nil, err
	}
	discardStaleMemberResults(results, publications, current, time.Now())
	return results, nil
}

func discardStaleMemberResults(results map[uuid.UUID]memberPolicyResult, publications, current map[uuid.UUID]journal.PolicyPublication, now time.Time) {
	for member, result := range results {
		if result.Err != nil {
			continue
		}
		latest, ok := current[member]
		sent := publications[member]
		if !ok || latest.Source != sent.Source || latest.Revision != sent.Revision {
			results[member] = memberPolicyResult{Err: journal.ErrStale}
		} else if !result.Ack.Current(sent.Revision, now, brokerAckMaxAge) {
			results[member] = memberPolicyResult{Err: brokercontrol.ErrInvalidStatus}
		}
	}
}

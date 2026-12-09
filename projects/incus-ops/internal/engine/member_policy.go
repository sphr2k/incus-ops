package engine

import (
	"bytes"
	"context"
	"maps"
	"slices"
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
	for _, member := range slices.SortedFunc(maps.Keys(publications), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }) {
		// Cap the whole attempt, including the acknowledgment read. Production
		// transport honors cancellation; the journal serializes actual sends.
		attempt, cancel := context.WithTimeout(ctx, 15*time.Second)
		ack, err := publishMemberPolicy(attempt, store, transport, member, publications[member])
		cancel()
		results[member] = memberPolicyResult{Ack: ack, Err: err}
	}
	return results, nil
}

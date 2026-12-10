package engine

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type secretRefreshControl struct {
	binding  string
	revision policy.Revision
	rpc      *brokercontrol.Client
	store    *journal.Journal
	source   journal.Revision
}

func (m secretRefreshControl) report(ctx context.Context) (policy.RefreshReport, bool) {
	report, err := readBrokerRefresh(ctx, m.rpc, m.revision)
	return report, err == nil && report.Current(m.revision, time.Now(), brokerAckMaxAge)
}

func (m secretRefreshControl) prepare(ctx context.Context) error {
	report, current := m.report(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !current {
		return errBinding
	}
	return m.rpc.PrepareStartup(ctx, m.revision, report.Session, m.binding, uuid.New())
}

// changed reports the activation scope of a fresh change without claiming it.
func (m secretRefreshControl) changed(ctx context.Context) string {
	report, current := m.report(ctx)
	result := report.Results[m.binding]
	if !current || result.State != policy.RefreshChanged || !result.Fresh(time.Now()) {
		return ""
	}
	return result.Activation
}

// consume claims the current change for exactly the given activation and
// reports whether that activation must now be performed. A restart is
// performed once per change. A Live change stays due until the broker has
// seen it applied, so a materialization that failed after the claim is
// repeated; it is idempotent and delivers Live scopes only.
func (m secretRefreshControl) consume(ctx context.Context, activation string) (bool, error) {
	report, current := m.report(ctx)
	now := time.Now()
	result := report.Results[m.binding]
	if !current || result.State != policy.RefreshChanged || !result.Fresh(now) || result.Activation != activation {
		return false, nil
	}
	if m.rpc == nil || m.store == nil {
		return false, errBinding
	}
	claim, err := m.store.PrepareRefreshClaim(ctx, m.source, m.binding, m.revision, report.Session, result.Startup, result.Event)
	if err != nil {
		return false, err
	}
	if claim.Consumed {
		return activation == policy.ActivationLive, nil
	}
	accepted, err := m.rpc.ClaimRefresh(ctx, m.revision, report.Session, m.binding, result.Startup, result.Event, claim.ID)
	if err != nil || !accepted {
		return false, err
	}
	return m.store.ConsumeRefreshClaim(ctx, m.source, m.binding, claim)
}

func (q *workQueue) refreshReason(ctx context.Context, n node, rev journal.Revision) string {
	if q.launch != nil && n.instance.Spec.PowerState == "Running" {
		grant, publication, err := q.readyGrant(ctx, n, rev)
		if err == nil {
			manager := secretRefreshControl{rpc: q.launch.rpc, binding: grant.ID, revision: publication}
			if report, current := manager.report(ctx); current {
				return report.Results[grant.ID].State
			}
		}
	}
	return ""
}

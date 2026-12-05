package engine

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type secretRefreshControl struct {
	ack, control *os.Root
	binding      string
	revision     policy.Revision
	rpc          *brokercontrol.Client
	store        *journal.Journal
	source       journal.Revision
}

func (m secretRefreshControl) report(ctx context.Context) (policy.RefreshReport, bool) {
	report, err := readBrokerRefresh(ctx, m.rpc, m.ack, m.revision)
	return report, err == nil && report.Current(m.revision, time.Now(), brokerAckMaxAge)
}

func (m secretRefreshControl) prepare(ctx context.Context) error {
	report, current := m.report(ctx)
	now := time.Now()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !current {
		return errBinding
	}
	intent := policy.StartupIntent{Session: report.Session, ID: uuid.New(), IssuedAt: now.UTC()}
	if m.control == nil {
		if m.rpc == nil {
			return errBinding
		}
		return m.rpc.PrepareStartup(ctx, m.revision, report.Session, m.binding, intent.ID)
	}
	if previous, err := policy.ReadStartup(m.control, m.binding); err == nil && previous.Session == report.Session {
		intent.Consumed = previous.Consumed
	}
	return m.write(intent)
}

func (m secretRefreshControl) consume(ctx context.Context) (bool, error) {
	report, current := m.report(ctx)
	now := time.Now()
	result := report.Results[m.binding]
	if !current || result.State != policy.RefreshChanged || !result.Fresh(now) {
		return false, nil
	}
	if m.control == nil {
		if m.rpc == nil || m.store == nil {
			return false, errBinding
		}
		claim, err := m.store.PrepareRefreshClaim(ctx, m.source, m.binding, m.revision, report.Session, result.Startup, result.Event)
		if err != nil || claim.Consumed {
			return false, err
		}
		accepted, err := m.rpc.ClaimRefresh(ctx, m.revision, report.Session, m.binding, result.Startup, result.Event, claim.ID)
		if err != nil || !accepted {
			return false, err
		}
		return m.store.ConsumeRefreshClaim(ctx, m.source, m.binding, claim)
	}
	intent, err := policy.ReadStartup(m.control, m.binding)
	if err != nil || intent.Session != report.Session || intent.ID != result.Startup || intent.Consumed == result.Event {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	// Record consumption before requesting native power changes. Recovery of
	// an already submitted stop or start belongs to the operation journal.
	intent.Consumed = result.Event
	if err := m.write(intent); err != nil {
		return false, err
	}
	return true, nil
}

func (m secretRefreshControl) write(intent policy.StartupIntent) error {
	data, err := json.Marshal(intent)
	if err != nil {
		return errBinding
	}
	return policy.WriteFile(m.control, policy.StartupFile(m.binding), data, 0o644)
}

func (q *workQueue) refreshReason(ctx context.Context, n node, rev journal.Revision) string {
	if q.launch != nil && n.instance.Spec.PowerState == "Running" {
		grant, publication, err := q.readyGrant(ctx, n, rev)
		if err == nil {
			manager := secretRefreshControl{ack: q.launch.ack, rpc: q.launch.rpc, binding: grant.ID, revision: publication}
			if report, current := manager.report(ctx); current {
				return report.Results[grant.ID].State
			}
		}
	}
	return ""
}

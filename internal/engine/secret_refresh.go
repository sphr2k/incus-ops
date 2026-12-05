package engine

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type secretRefreshControl struct {
	ack, control *os.Root
	binding      string
	revision     policy.Revision
}

func (m secretRefreshControl) report(now time.Time) (policy.RefreshReport, bool) {
	report, err := policy.ReadRefreshReport(m.ack)
	return report, err == nil && report.Current(m.revision, now, brokerAckMaxAge)
}

func (m secretRefreshControl) prepare(ctx context.Context) error {
	now := time.Now()
	report, current := m.report(now)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !current {
		return errBinding
	}
	intent := policy.StartupIntent{Session: report.Session, ID: uuid.New(), IssuedAt: now.UTC()}
	if previous, err := policy.ReadStartup(m.control, m.binding); err == nil && previous.Session == report.Session {
		intent.Consumed = previous.Consumed
	}
	return m.write(intent)
}

func (m secretRefreshControl) consume(ctx context.Context) (bool, error) {
	now := time.Now()
	report, current := m.report(now)
	result := report.Results[m.binding]
	if !current || result.State != policy.RefreshChanged || !result.Fresh(now) {
		return false, nil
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
			manager := secretRefreshControl{ack: q.launch.ack, binding: grant.ID, revision: publication}
			if report, current := manager.report(time.Now()); current {
				return report.Results[grant.ID].State
			}
		}
	}
	return ""
}

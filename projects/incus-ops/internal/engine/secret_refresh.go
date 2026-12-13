package engine

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

type secretRefreshControl struct {
	binding   string
	node      node
	native    *incusapi.Writer
	revision  policy.Revision
	rpc       *brokercontrol.Client
	store     *journal.Journal
	source    journal.Revision
	liveClaim journal.RefreshClaim
	liveRun   journal.SecretRecovery
	// liveOnly: the binding has no Restart-scoped output at all.
	liveOnly bool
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

// The wrapper receipt covers preparation. Require a later native read of the
// current running incarnation before reporting its startup configuration.
func startupCorroborated(instance *api.Instance, result policy.RefreshResult, now time.Time) bool {
	return instance != nil && instance.StatusCode == api.Running && result.Startup != uuid.Nil &&
		!result.StartupConfirmedAt.IsZero() && !result.StartupConfirmedAt.After(now) &&
		receiptMatchesStart(instance, result.StartupConfirmedAt)
}

func (m secretRefreshControl) running(ctx context.Context) (journal.Entry, *api.Instance, journal.SecretRecovery, bool) {
	entry, err := m.store.Get(ctx, m.node.key)
	if err != nil {
		return journal.Entry{}, nil, journal.SecretRecovery{}, false
	}
	instance, _, err := m.native.GetInstance(ctx, m.node.key.Name)
	if err != nil || !currentBoundRun(m.node, entry, instance) || entry.Launch.BindingID != m.binding ||
		instance.LastUsedAt.IsZero() {
		return journal.Entry{}, nil, journal.SecretRecovery{}, false
	}
	run := journal.SecretRecovery{BindingID: m.binding, NativeUUID: entry.Applied.NativeUUID, StartedAt: instance.LastUsedAt}
	return entry, instance, run, true
}

func recoveryDue(now time.Time, entry journal.Entry, run journal.SecretRecovery, result policy.RefreshResult) bool {
	unknown := result.State == policy.RefreshUnconfirmed || result.LiveRecovery() ||
		(!result.StartupConfirmedAt.IsZero() && result.StartupConfirmedAt.Before(run.StartedAt))
	return unknown && !entry.SecretRecovery.Covers(run) && now.Sub(run.StartedAt) >= policy.StartupWindow
}

func (m secretRefreshControl) recoverStartup(ctx context.Context) (bool, error) {
	report, current := m.report(ctx)
	if !current || m.liveOnly {
		return false, nil
	}
	entry, _, run, running := m.running(ctx)
	if !running || !recoveryDue(time.Now(), entry, run, report.Results[m.binding]) {
		return false, nil
	}
	// Recheck after the native read. A receipt may have arrived while
	// Incus was answering, or the broker may have lost its session.
	latest, current := m.report(ctx)
	if !current || latest.Session != report.Session || !recoveryDue(time.Now(), entry, run, latest.Results[m.binding]) {
		return false, nil
	}
	return m.store.ReconcileSecretRecovery(ctx, m.node.key, m.source, m.revision, run, false)
}

func liveRecoveryCurrent(result policy.RefreshResult, run journal.SecretRecovery, now time.Time) bool {
	return result.LiveRecovery() && result.CheckedAt.After(run.StartedAt) && !result.CheckedAt.After(now)
}

// changeOf returns the fresh changed result of this binding, if any.
func (m secretRefreshControl) changeOf(ctx context.Context) (policy.RefreshReport, policy.RefreshResult, journal.SecretRecovery, bool) {
	report, current := m.report(ctx)
	result := report.Results[m.binding]
	if !current || result.State != policy.RefreshChanged || !result.Fresh(time.Now()) {
		return report, policy.RefreshResult{}, journal.SecretRecovery{}, false
	}
	var run journal.SecretRecovery
	if m.native != nil {
		_, instance, currentRun, running := m.running(ctx)
		now := time.Now()
		if !running || !(startupCorroborated(instance, result, now) || liveRecoveryCurrent(result, currentRun, now)) {
			return report, policy.RefreshResult{}, journal.SecretRecovery{}, false
		}
		run = currentRun
	}
	return report, m.named(result), run, true
}

// named fills in the scopes of a change from a broker that does not name
// them yet: only a binding without any Restart-scoped output can have changed
// live.
func (m secretRefreshControl) named(result policy.RefreshResult) policy.RefreshResult {
	if result.State == policy.RefreshChanged && !result.Restart && !result.Live {
		result.Restart, result.Live = !m.liveOnly, m.liveOnly
	}
	return result
}

// changed reports the scopes of a fresh change without claiming it.
func (m secretRefreshControl) changed(ctx context.Context) reconcile.ChangedScopes {
	report, result, _, changed := m.changeOf(ctx)
	scopes := reconcile.ChangedScopes{Restart: result.Restart, Live: result.Live}
	if m.native != nil && !m.liveOnly && (!changed || result.LiveRecovery()) && report.Current(m.revision, time.Now(), brokerAckMaxAge) {
		entry, _, run, running := m.running(ctx)
		scopes.Recover = running && recoveryDue(time.Now(), entry, run, report.Results[m.binding])
	}
	return scopes
}

// consume claims the current change for the given activation and reports
// whether that activation must now be performed. A restart is performed once
// per change. A Live change stays due until the broker has settled it, so a
// materialization that failed after the claim is repeated; it is idempotent
// and delivers Live scopes only.
func (m *secretRefreshControl) consume(ctx context.Context, activation string) (bool, error) {
	if activation == policy.ActivationLive {
		m.liveClaim, m.liveRun = journal.RefreshClaim{}, journal.SecretRecovery{}
	}
	report, result, run, changed := m.changeOf(ctx)
	if !changed || (activation == policy.ActivationLive && !result.Live) || (activation == policy.ActivationRestart && !result.Restart) {
		return false, nil
	}
	if m.rpc == nil || m.store == nil {
		return false, errBinding
	}
	claim, err := m.store.PrepareRefreshClaim(ctx, m.source, m.binding, m.revision, report.Session, result.Startup, result.Event, activation)
	if err != nil {
		return false, err
	}
	if claim.Consumed {
		// Never repeat a restart, and never let a claim admitted under
		// another revision or for a restart turn into a Live activation.
		if activation != policy.ActivationLive || claim.Activation != activation || claim.Revision != m.revision {
			return false, nil
		}
		m.liveClaim, m.liveRun = claim, run
		return true, nil
	}
	if claim.Activation != activation {
		return false, nil
	}
	accepted, err := m.rpc.ClaimRefresh(ctx, m.revision, report.Session, m.binding, result.Startup, result.Event, claim.ID)
	if err != nil || !accepted {
		return false, err
	}
	consumed, err := m.store.ConsumeRefreshClaim(ctx, m.source, m.binding, claim)
	if consumed && err == nil && activation == policy.ActivationLive {
		claim.Consumed = true
		m.liveClaim, m.liveRun = claim, run
	}
	return consumed, err
}

func (m *secretRefreshControl) liveCurrent(ctx context.Context) error {
	claim := m.liveClaim
	report, result, run, changed := m.changeOf(ctx)
	if !claim.Consumed || !changed || !result.Live || report.Revision != claim.Revision ||
		report.Session != claim.Session || result.Startup != claim.Startup || result.Event != claim.Event ||
		run.BindingID != m.liveRun.BindingID || run.NativeUUID != m.liveRun.NativeUUID ||
		!run.StartedAt.Equal(m.liveRun.StartedAt) {
		return errBinding
	}
	return nil
}

// liveApplied settles only the claim used for this materialization.
func (m *secretRefreshControl) liveApplied(ctx context.Context) error {
	claim := m.liveClaim
	if !claim.Consumed {
		return nil
	}
	if err := m.liveCurrent(ctx); err != nil {
		return err
	}
	confirmed, err := m.rpc.ConfirmLiveApplied(ctx, claim.Revision, claim.Session, m.binding, claim.Startup, claim.Event, claim.ID)
	if err != nil {
		return err
	}
	if !confirmed {
		return errBinding
	}
	return nil
}

// refreshEvidence reports the refresh state of a running bound instance and
// its configuration delivery. A changed Restart scope whose restart is not
// authorized is named explicitly: the instance keeps running with the
// configuration of its last start.
func (q *workQueue) refreshEvidence(ctx context.Context, n node, rev journal.Revision) (string, *deploymentstatus.ConfigurationDelivery) {
	launch, err := q.launcherFor(n.memberID())
	if err != nil || launch == nil || n.instance.Spec.PowerState != "Running" {
		return "", nil
	}
	grant, publication, err := q.readyGrant(ctx, launch, n, rev)
	if err != nil {
		return "", nil
	}
	manager := secretRefreshControl{rpc: launch.rpc, binding: grant.ID, revision: publication, liveOnly: liveOnly(grant)}
	status, err := launch.rpc.GetStatus(ctx)
	if err != nil {
		return "", nil
	}
	report, err := brokercontrol.RefreshReport(status, publication, time.Now(), brokerAckMaxAge)
	if err != nil {
		return "", nil
	}
	// Only use a preparation receipt with a later observation of the current
	// running incarnation. A previous run's generation is not current.
	result := manager.named(report.Results[grant.ID])
	manager.native, manager.store, manager.node = launch.native, q.store, n
	entry, instance, run, running := manager.running(ctx)
	now := time.Now()
	if !running || !startupCorroborated(instance, result, now) {
		if !running || !liveRecoveryCurrent(result, run, now) {
			result = policy.RefreshResult{State: policy.RefreshUnconfirmed, CheckedAt: result.CheckedAt}
		}
	} else {
		if entry.SecretRecovery.Covers(run) && grant.RefreshInterval > 0 {
			if _, err := q.store.ReconcileSecretRecovery(ctx, n.key, rev, publication, run, true); err != nil {
				return "secret_recovery_record_pending", nil
			}
		}
		if len(n.certificates) > 0 && launch.material != nil {
			if issued, known := launch.material.issuedFor(publication, grant); known {
				if _, err := issued.observe(status, launch.rpc.Scope(), grant, time.Now()); err == nil {
					if err := q.retainCertificateApplication(ctx, launch.native, n, rev, publication, result); err != nil {
						return "certificate_application_record_pending", nil
					}
				}
			}
		}
	}
	if grant.RefreshInterval <= 0 {
		return "", nil
	}
	authorized := reconcile.RestartAuthorized(n.instance.Spec, launch.options.AllowPower)
	delivery := configurationDelivery(result, scopesOf(grant), authorized)
	if result.State == policy.RefreshChanged {
		return changedReason(result, authorized), &delivery
	}
	if result.State == policy.RefreshUnchanged && result.LiveRecovery() && !manager.liveOnly {
		return policy.RefreshUnconfirmed, &delivery
	}
	return result.State, &delivery
}

// changedReason names a fresh change on a running instance. A pending restart
// that is not authorized is the one case nothing will resolve on its own.
func changedReason(result policy.RefreshResult, restartAuthorized bool) string {
	if result.Restart && !restartAuthorized {
		return configurationRestartPending
	}
	return policy.RefreshChanged
}

// configurationRestartPending: Restart-scoped configuration changed, and the
// running instance may not be restarted to activate it.
const configurationRestartPending = "configuration_restart_pending"

// liveOnly reports whether every output of the binding is a Live file.
func liveOnly(grant policy.Binding) bool {
	if len(grant.Env) > 0 || len(grant.Files) == 0 {
		return false
	}
	for target := range grant.Files {
		if grant.FileActivations[target] != policy.ActivationLive {
			return false
		}
	}
	return true
}

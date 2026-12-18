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
	binding  string
	node     node
	native   *incusapi.Writer
	revision policy.Revision
	rpc      *brokercontrol.Client
	store    *journal.Journal
	source   journal.Revision
	// pacer paces this instance's starts. Its state is reconciler memory only.
	pacer     *reconcile.StartPacer
	liveClaim journal.RefreshClaim
	// liveStarted is the start of the native run that the consumed Live claim
	// was materialized for.
	liveStarted time.Time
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
		return &bindingError{
			reason:   "broker_refresh_unreported",
			detail:   formatBindingContext(m.node, m.node.memberID(), "broker refresh state is missing or stale before startup"),
			nextStep: "Wait for the broker to report current refresh state.",
		}
	}
	return m.rpc.PrepareStartup(ctx, m.revision, report.Session, m.binding, uuid.New())
}

// running reads the native run of this binding's workload. The run is
// identified by its start, which Incus records as the last use.
func (m secretRefreshControl) running(ctx context.Context) (*api.Instance, bool) {
	if m.native == nil || m.store == nil {
		return nil, false
	}
	entry, err := m.store.Get(ctx, m.node.key)
	if err != nil {
		return nil, false
	}
	instance, _, err := m.native.GetInstance(ctx, m.node.key.Name)
	if err != nil || !currentBoundRun(m.node, entry, instance) || entry.Launch.BindingID != m.binding ||
		instance.LastUsedAt.IsZero() {
		return nil, false
	}
	return instance, true
}

// changeOf returns the fresh changed result of this binding, if any.
func (m secretRefreshControl) changeOf(ctx context.Context) (policy.RefreshReport, policy.RefreshResult, bool) {
	report, current := m.report(ctx)
	result := report.Results[m.binding]
	if !current || result.State != policy.RefreshChanged || !result.Fresh(time.Now()) {
		return report, policy.RefreshResult{}, false
	}
	return report, m.named(result), true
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

// changed reports the scopes of a fresh change without claiming it, and
// whether the current run of a Restart-scoped binding needs its one
// authorized recovery restart.
func (m secretRefreshControl) changed(ctx context.Context) reconcile.ChangedScopes {
	report, current := m.report(ctx)
	if !current {
		return reconcile.ChangedScopes{}
	}
	now := time.Now()
	result := m.named(report.Results[m.binding])
	var scopes reconcile.ChangedScopes
	if result.State == policy.RefreshChanged && result.Fresh(now) {
		scopes.Restart, scopes.Live = result.Restart, result.Live
	}
	if m.pacer != nil && !m.liveOnly {
		instance, running := m.running(ctx)
		scopes.Recover = running && m.recoveryDue(report, instance)
	}
	return scopes
}

// recoveryDue reports whether the current run lacks a startup confirmed in
// the broker session, so that it may be recovered once the wait has passed.
func (m secretRefreshControl) recoveryDue(report policy.RefreshReport, instance *api.Instance) bool {
	now := time.Now()
	sessionSince := m.pacer.ObserveSession(report.Session, now)
	return recoveryEligible(now, instance, m.named(report.Results[m.binding]), sessionSince)
}

// recoverStartup rechecks, right before the stop, that the current run of a
// Restart-scoped binding still lacks a confirmed startup. It returns the start
// of that run, which the stop has to observe.
func (m secretRefreshControl) recoverStartup(ctx context.Context) (time.Time, bool) {
	if m.liveOnly || m.pacer == nil {
		return time.Time{}, false
	}
	report, current := m.report(ctx)
	if !current {
		return time.Time{}, false
	}
	instance, running := m.running(ctx)
	if !running || !m.recoveryDue(report, instance) {
		return time.Time{}, false
	}
	// Recheck after the native read. A receipt or a new broker session may
	// have arrived while Incus was answering.
	latest, current := m.report(ctx)
	if !current || latest.Session != report.Session || !m.recoveryDue(latest, instance) {
		return time.Time{}, false
	}
	return instance.LastUsedAt, true
}

// settle clears the start pacing once the current run has a confirmed
// startup. It is called before each pass of the bound instance.
func (m secretRefreshControl) settle(ctx context.Context) {
	if m.pacer == nil {
		return
	}
	report, current := m.report(ctx)
	if !current {
		return
	}
	now := time.Now()
	m.pacer.ObserveSession(report.Session, now)
	instance, running := m.running(ctx)
	if running && startupCorroborated(instance, m.named(report.Results[m.binding]), now) {
		m.pacer.Confirm()
	}
}

// consume claims the current change for the given activation and reports
// whether that activation must now be performed. A restart is performed once
// per change. A Live change stays due until the broker has settled it, so a
// materialization that failed after the claim is repeated; it is idempotent
// and delivers Live scopes only.
func (m *secretRefreshControl) consume(ctx context.Context, activation string) (bool, error) {
	if activation == policy.ActivationLive {
		m.liveClaim, m.liveStarted = journal.RefreshClaim{}, time.Time{}
	}
	report, result, changed := m.changeOf(ctx)
	if !changed || (activation == policy.ActivationLive && !result.Live) || (activation == policy.ActivationRestart && !result.Restart) {
		return false, nil
	}
	if m.rpc == nil || m.store == nil {
		return false, &bindingError{
			reason:   "broker_refresh_unavailable",
			detail:   formatBindingContext(m.node, m.node.memberID(), "broker RPC or store unavailable for refresh"),
			nextStep: "Wait for the broker connection to become ready.",
		}
	}
	started, err := m.liveRunStart(ctx, activation)
	if err != nil || (activation == policy.ActivationLive && m.native != nil && started.IsZero()) {
		return false, err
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
		m.liveClaim, m.liveStarted = claim, started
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
		m.liveClaim, m.liveStarted = claim, started
	}
	return consumed, err
}

// liveRunStart returns the start of the running native run for a Live claim.
// A restart claim needs no run identity. Without a native reader the run is
// not identified, as before this check existed.
func (m secretRefreshControl) liveRunStart(ctx context.Context, activation string) (time.Time, error) {
	if activation != policy.ActivationLive || m.native == nil {
		return time.Time{}, nil
	}
	instance, running := m.running(ctx)
	if !running {
		return time.Time{}, nil
	}
	return instance.LastUsedAt, nil
}

func (m *secretRefreshControl) liveCurrent(ctx context.Context) error {
	claim := m.liveClaim
	report, result, changed := m.changeOf(ctx)
	if !claim.Consumed || !changed || !result.Live || report.Revision != claim.Revision ||
		report.Session != claim.Session || result.Startup != claim.Startup || result.Event != claim.Event {
		return &bindingError{
			reason:   "secret_refresh_claim_stale",
			detail:   formatBindingContext(m.node, m.node.memberID(), "live secret refresh claim is no longer current"),
			nextStep: "Wait for the next reconcile pass to claim the updated refresh event.",
		}
	}
	// The materialization is only for the native run it was claimed in. A
	// replacement run may have read other files.
	started, err := m.liveRunStart(ctx, policy.ActivationLive)
	if err != nil || (m.native != nil && (started.IsZero() || !started.Equal(m.liveStarted))) {
		return &bindingError{
			reason:   "secret_refresh_run_changed",
			detail:   formatBindingContext(m.node, m.node.memberID(), "instance restarted during live secret refresh"),
			nextStep: "Wait for the next reconcile pass against the new instance run.",
		}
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
		return &bindingError{
			reason:   "broker_live_refresh_unconfirmed",
			detail:   formatBindingContext(m.node, m.node.memberID(), "broker did not confirm live secret application"),
			nextStep: "Wait for the broker to confirm live secret delivery.",
		}
	}
	return nil
}

// startupCorroborated reports whether a preparation receipt was confirmed for
// the native run that the instance is in now. A receipt alone, or one from an
// earlier run, proves nothing.
func startupCorroborated(instance *api.Instance, result policy.RefreshResult, now time.Time) bool {
	return instance != nil && instance.StatusCode == api.Running && result.Startup != uuid.Nil &&
		!result.StartupConfirmedAt.IsZero() && !result.StartupConfirmedAt.After(now) &&
		receiptMatchesStart(instance, result.StartupConfirmedAt)
}

// liveRecoveryCurrent reports whether a settled Live recovery was delivered
// into the native run that the instance is in now.
func liveRecoveryCurrent(result policy.RefreshResult, runStart, now time.Time) bool {
	return result.LiveRecovery() && !runStart.IsZero() && result.CheckedAt.After(runStart) && !result.CheckedAt.After(now)
}

// recoveryEligible reports whether the current run of a running instance has
// no confirmed startup in the broker's session and the startup window has
// passed since the later of the run start and the session start. Provider
// outage is not evidence against the run, and a restart needs its material.
func recoveryEligible(now time.Time, instance *api.Instance, result policy.RefreshResult, sessionSince time.Time) bool {
	if instance == nil || instance.StatusCode != api.Running || result.State == policy.RefreshUnavailable {
		return false
	}
	if startupCorroborated(instance, result, now) || liveRecoveryCurrent(result, instance.LastUsedAt, now) {
		return false
	}
	since := instance.LastUsedAt
	if sessionSince.After(since) {
		since = sessionSince
	}
	return now.Sub(since) >= policy.StartupWindow
}

// currentEvidence is the broker result when it describes the native run that
// is running now. Anything else is unconfirmed for this run.
func currentEvidence(instance *api.Instance, running bool, result policy.RefreshResult, now time.Time) policy.RefreshResult {
	if running && (startupCorroborated(instance, result, now) || liveRecoveryCurrent(result, instance.LastUsedAt, now)) {
		return result
	}
	return policy.RefreshResult{State: policy.RefreshUnconfirmed, CheckedAt: result.CheckedAt}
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
	manager := secretRefreshControl{node: n, native: launch.native, store: q.store, source: rev,
		rpc: launch.rpc, binding: grant.ID, revision: publication, liveOnly: liveOnly(grant), pacer: q.startPacer(n.key)}
	status, err := launch.rpc.GetStatus(ctx)
	if err != nil {
		return "", nil
	}
	report, err := brokercontrol.RefreshReport(status, publication, time.Now(), brokerAckMaxAge)
	if err != nil {
		return "", nil
	}
	now := time.Now()
	raw := manager.named(report.Results[grant.ID])
	instance, running := manager.running(ctx)
	// The evidence describes the current native run or nothing. A pending
	// restart stays pending, but a previous run's receipt is not evidence.
	result := currentEvidence(instance, running, raw, now)
	if len(n.certificates) > 0 && launch.material != nil {
		if issued, known := launch.material.issuedFor(publication, grant); known {
			if _, err := issued.observe(status, launch.rpc.Scope(), grant, now); err == nil {
				if err := q.retainCertificateApplication(ctx, launch.native, n, rev, publication, result); err != nil {
					return "certificate_application_record_pending", nil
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
	if running && !manager.liveOnly && !authorized && manager.recoveryDue(report, instance) {
		// The current run needs one restart that is not authorized.
		delivery.Restart = deploymentstatus.ScopeDelivery{State: deploymentstatus.ScopeRestartPending, Reason: configurationRestartPending}
		return configurationRestartPending, &delivery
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

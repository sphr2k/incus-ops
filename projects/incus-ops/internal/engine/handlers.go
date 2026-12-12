package engine

import (
	"context"
	"strings"
	"sync"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/logging"
	"github.com/sphr2k/incus-ops/internal/managementplan"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

const (
	defaultOrdinaryConcurrency uint = 2
	defaultSlowConcurrency     uint = 1
)

type targetKind uint8

const (
	targetFileCollection targetKind = iota
	targetProject
	targetPool
	targetNetwork
	targetRetired
	targetNode
)

type reconcileTarget struct {
	kind targetKind
	id   resource.ID
	node node
}

type handlerResult struct {
	status    actionStatus
	attempted bool
	err       error
}

type nativeHandler func(ctx context.Context, target reconcileTarget, active sourceSpec) handlerResult

// keyLocker serializes reconciliation and mutations per native resource identity
// so higher scheduler concurrency never permits concurrent writes to the same key.
type keyLocker struct {
	mu    sync.Mutex
	locks map[resource.ID]*keyLockEntry
}

type keyLockEntry struct {
	mu   sync.Mutex
	refs int
}

func (l *keyLocker) Lock(id resource.ID) func() {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = make(map[resource.ID]*keyLockEntry)
	}
	entry := l.locks[id]
	if entry == nil {
		entry = &keyLockEntry{}
		l.locks[id] = entry
	}
	entry.refs++
	l.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		l.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(l.locks, id)
		}
		l.mu.Unlock()
	}
}

// capacityGate bounds concurrent slow import/operation work with non-blocking
// admission so stalled imports cannot exhaust ordinary reconciliation workers.
type capacityGate struct {
	mu    sync.Mutex
	limit int
	inUse int
}

func newCapacityGate(limit int) *capacityGate {
	if limit <= 0 {
		limit = 1
	}
	return &capacityGate{limit: limit}
}

func (g *capacityGate) TryAcquire() (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.limit <= 0 {
		g.limit = int(defaultSlowConcurrency)
	}
	if g.inUse >= g.limit {
		return nil, false
	}
	g.inUse++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.inUse--
			g.mu.Unlock()
		})
	}, true
}

func classifyTarget(id resource.ID, active sourceSpec) reconcileTarget {
	switch {
	case id == fileProjectionGC:
		return reconcileTarget{kind: targetFileCollection, id: id}
	case id == managedProjectID:
		return reconcileTarget{kind: targetProject, id: id}
	case strings.HasPrefix(id, poolPrefix):
		return reconcileTarget{kind: targetPool, id: id}
	case strings.HasPrefix(id, networkPrefix):
		return reconcileTarget{kind: targetNetwork, id: id}
	}
	if n, desired := active.graph.nodes[id]; desired {
		return reconcileTarget{kind: targetNode, id: id, node: n}
	}
	return reconcileTarget{kind: targetRetired, id: id}
}

func (q *workQueue) slowGate() *capacityGate {
	q.slowOnce.Do(func() {
		if q.slowSlots == nil {
			limit := q.slowConcurrency
			if limit == 0 {
				limit = defaultSlowConcurrency
			}
			q.slowSlots = newCapacityGate(int(limit))
		}
	})
	return q.slowSlots
}

func (q *workQueue) needsSlowSlot(ctx context.Context, target reconcileTarget) bool {
	if target.kind != targetNode || target.node.instance == nil {
		return false
	}
	hasImageSource := target.node.diskImage != nil || target.node.instance.Spec.RegistryTarget != nil || target.node.instance.Spec.Source != nil
	if !hasImageSource {
		return false
	}
	// Existing observed instances only run ordinary updates/power changes unless
	// they have not yet been applied or are undergoing a pending image rebuild.
	if q.st != nil {
		if _, err := q.st.Get(ctx, target.node.observation().Pointer()); err == nil {
			if q.store == nil {
				return false
			}
			entry, err := q.store.Get(ctx, target.node.key)
			if err == nil && entry.Applied != nil && entry.Pending == nil {
				return false
			}
		}
	}
	return true
}

func (q *workQueue) handlerFor(kind targetKind) nativeHandler {
	if q.handlers != nil {
		if h, ok := q.handlers[kind]; ok && h != nil {
			return h
		}
	}
	switch kind {
	case targetProject:
		return q.handleProject
	case targetPool:
		return q.handlePool
	case targetNetwork:
		return q.handleNetwork
	case targetRetired:
		return q.handleRetired
	case targetNode:
		return q.handleNode
	default:
		return nil
	}
}

func (q *workQueue) handleProject(ctx context.Context, _ reconcileTarget, active sourceSpec) handlerResult {
	err := q.reconcileProject(ctx, active)
	return handlerResult{
		status:    actionStatus{Revision: active.Revision, Ready: err == nil},
		attempted: true,
		err:       err,
	}
}

func (q *workQueue) handlePool(ctx context.Context, target reconcileTarget, active sourceSpec) handlerResult {
	approval, err := q.reconcilePool(ctx, target.id, active)
	return handlerResult{
		status: actionStatus{
			Revision:         active.Revision,
			AdoptionApproval: journal.Digest(approval),
			Ready:            err == nil,
		},
		attempted: true,
		err:       err,
	}
}

func (q *workQueue) handleNetwork(ctx context.Context, target reconcileTarget, active sourceSpec) handlerResult {
	err := q.reconcileNetwork(ctx, target.id, active)
	return handlerResult{
		status:    actionStatus{Revision: active.Revision, Ready: err == nil},
		attempted: true,
		err:       err,
	}
}

func (q *workQueue) handleRetired(ctx context.Context, target reconcileTarget, active sourceSpec) handlerResult {
	result := actionStatus{Revision: active.Revision}
	if !active.Fresh {
		result.Reason = "source_unverified"
		return handlerResult{status: result}
	}
	if q.recoverer != nil {
		// Journal recovery keeps prune disabled and does not create prune intents
		// for resources absent from Git.
		result.Ready = true
		result.Reason = "journal_recovery_prune_disabled"
		return handlerResult{status: result, attempted: true}
	}
	retained, err := q.retain(ctx, target.id, active.Revision)
	result.Retained = retained
	return handlerResult{status: result, attempted: true, err: err}
}

func (q *workQueue) handleNode(ctx context.Context, target reconcileTarget, active sourceSpec) handlerResult {
	result := actionStatus{Revision: active.Revision}
	if !active.Fresh {
		result.Reason = "source_unverified"
		return handlerResult{status: result}
	}
	n := target.node
	// Identify the COSI observation that triggered this attempt. If
	// reconciliation races a later event, dependents wait for its pass.
	if seen, readErr := q.st.Get(ctx, n.observation().Pointer()); readErr == nil {
		result.Observed = seen.Metadata().Version().Value()
	}
	var err error
	switch {
	case q.checkProject(ctx, active) != nil:
		err = incusapi.ErrManagedProject
	case active.graph.managementPending():
		err = errManagementUnavailable
	case active.graph.managementRole(n.key):
		err = q.reconcileManagementRole(ctx, n, active.Revision, active.graph.logLevel())
	case q.adopter != nil:
		targetAdoption := reconcile.Adoption{Key: n.key, Instance: n.instance, Volume: n.volume, Bound: n.bound || n.binding != nil}
		result.AdoptionApproval, err = q.adopter.Adopt(ctx, targetAdoption, active.Revision, q.adoptionApprovals)
	case q.recoverer != nil:
		result.JournalRecoveryApproval, result.JournalRecoverable, result.Reason, err = q.recoverJournal(ctx, n, active)
	case q.memberHold(n) != nil:
		// Never fall back to the original member's launch artifacts,
		// broker or image workers for a node placed elsewhere.
		err = q.memberHold(n)
	case n.binding != nil:
		if q.stager == nil {
			err = errBinding
		} else {
			err = q.reconcileBound(ctx, n, active.Revision)
		}
	case n.instance != nil:
		result.Reason, err = q.reconcileInstanceNode(ctx, n, active.Revision)
	case n.volume != nil:
		var applier *reconcile.Applier
		if applier, err = q.on(ctx, q.applier, n.memberID()); err == nil {
			err = applier.Volume(ctx, *n.volume, active.Revision)
		}
	}
	result.Ready = err == nil
	if n.instance != nil && n.binding != nil && n.binding.RefreshInterval > 0 && q.stager != nil && q.memberHold(n) == nil {
		// Delivery evidence is independent of this pass: an instance blocked
		// for another reason still reports what its workload has applied.
		reason, delivery := q.refreshEvidence(ctx, n, active.Revision)
		result.Configuration = delivery
		if err == nil {
			result.Reason = reason
		}
	}
	return handlerResult{status: result, attempted: true, err: err}
}

func (q *workQueue) reconcileInstanceNode(ctx context.Context, n node, rev journal.Revision) (string, error) {
	stopped := n.instance.Spec.PowerState == "Stopped"
	revoked, err := q.revokeBound(ctx, n.key, rev, stopped)
	if err != nil {
		return "", err
	}
	if revoked {
		if stopped {
			return statusReason(errRevoked), nil
		}
		return "", errRevoked
	}
	n, err = q.withFiles(ctx, n, rev, reconcileResource)
	if err != nil {
		return "", err
	}
	applier, err := q.on(ctx, q.applier, n.memberID())
	if err != nil {
		return "", err
	}
	applier = applier.WithLiveFiles(n.liveFileDevices())
	if n.diskImage != nil {
		return "", applier.DiskInstance(ctx, *n.instance, rev, *n.diskImage)
	}
	return "", applier.Instance(ctx, *n.instance, rev)
}

func (q *workQueue) reconcileManagementRole(ctx context.Context, n node, rev journal.Revision, level string) error {
	// The management roles live on the original member in cluster mode,
	// whose writer is the queue's native one.
	if q.native == nil {
		return errManagementUnavailable
	}
	live, tag, err := q.native.GetInstance(ctx, n.key.Name)
	if err != nil {
		return errManagementUnavailable
	}
	decision := q.managementRole(n.key).Runtime(live, n.instance.Spec.Incus.Config)
	if !decision.Ready() {
		return errManagementUnavailable
	}
	changes := decision.Limits
	levelChanged := logLevelDiffers(live.Config, level)
	if (len(changes) == 0 && !levelChanged) || !q.apply {
		return nil
	}
	if live.Type != string(api.InstanceTypeContainer) || live.Ephemeral {
		return reconcile.ErrUnsupported
	}
	if err := q.authorize(ctx, n.key, rev, updateManagementLimits); err != nil {
		return err
	}
	payload := live.Writable()
	payload.Config = withLogLevel(ownership.ApplyInstanceLimitChanges(live.Config, changes), level)
	payload.Restore, payload.Stateful = "", false
	id, err := q.native.UpdateInstance(ctx, n.key.Name, tag, payload)
	if err != nil {
		return err
	}
	op, err := q.native.WaitOperation(ctx, id)
	if err != nil || op.StatusCode != api.Success {
		return errManagementUnavailable
	}
	observed, _, err := q.native.GetInstance(ctx, n.key.Name)
	if err != nil {
		return errManagementUnavailable
	}
	if after := q.managementRole(n.key).Runtime(observed, n.instance.Spec.Incus.Config); !after.Ready() || len(after.Limits) != 0 {
		return errManagementUnavailable
	}
	if levelChanged && observed.StatusCode == api.Running {
		// The process reads its log level at start. Restarting the
		// reconciler's own role ends this process; it resumes from the
		// journal like after any restart.
		id, err := q.native.ChangePower(ctx, n.key.Name, "restart")
		if err != nil {
			return err
		}
		if op, err := q.native.WaitOperation(ctx, id); err != nil || op.StatusCode != api.Success {
			return errManagementUnavailable
		}
	}
	return nil
}

// logLevelDiffers reports whether a declared log level differs from the
// role's environment key. Without a declared level the key is left to the
// operator.
func logLevelDiffers(config api.ConfigMap, level string) bool {
	return level != "" && config[logging.EnvConfigKey] != level
}

// withLogLevel sets the role's log level environment key to a declared
// level and leaves it unchanged without one.
func withLogLevel(config api.ConfigMap, level string) api.ConfigMap {
	if level != "" {
		config[logging.EnvConfigKey] = level
	}
	return config
}

// managementRole is the reconciler's own role under the active identity.
func (q *workQueue) managementRole(key manifest.Identity) managementplan.Role {
	return managementplan.Role{Name: key.Name, Project: key.Project, Owner: q.controller, Identity: q.managementIdentity}
}

func (q *workQueue) recoverJournal(ctx context.Context, n node, active sourceSpec) (journal.Digest, int, string, error) {
	q.recoveryMu.Lock()
	defer q.recoveryMu.Unlock()
	plan, err := q.recoverer.ApplyJournalRecovery(ctx, recoveryTargets(active.graph), active.Revision, q.journalRecoveryApprovals)
	itemReason := recoveryItemReason(plan, n.key)
	if err != nil {
		return plan.Approval, plan.Recoverable, itemReason, err
	}
	if itemReason != "" {
		return plan.Approval, plan.Recoverable, itemReason, reconcile.ErrJournalRecoveryUnavailable
	}
	entry, err := q.store.Get(ctx, n.key)
	if err != nil {
		return plan.Approval, plan.Recoverable, "", err
	}
	if entry.Applied == nil {
		return plan.Approval, plan.Recoverable, "journal_recovery_pending", reconcile.ErrJournalRecoveryUnavailable
	}
	return plan.Approval, plan.Recoverable, "", nil
}

func recoveryTargets(g *graph) []reconcile.RecoveryTarget {
	if g == nil {
		return nil
	}
	targets := make([]reconcile.RecoveryTarget, 0, len(g.nodes))
	for _, n := range g.nodes {
		if n.instance == nil && n.volume == nil {
			continue
		}
		// Management roles use the dedicated limits path; including them here
		// makes recoverResource authorize fail and aborts the whole plan.
		if g.managementRole(n.key) {
			continue
		}
		targets = append(targets, reconcile.RecoveryTarget{Key: n.key, Instance: n.instance, Volume: n.volume})
	}
	return targets
}

func recoveryItemReason(plan reconcile.JournalRecoveryPlan, key manifest.Identity) string {
	for _, item := range plan.Items {
		if item.Key != key || item.Class == reconcile.RecoveryRecoverable {
			continue
		}
		if item.Reason != "" {
			return item.Reason
		}
		return string(item.Class)
	}
	return ""
}

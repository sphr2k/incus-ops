package engine

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/google/uuid"
	"github.com/siderolabs/gen/optional"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

const statusType = "ActionStatuses.incus-ops.io"
const intentType = "ResourceIntents.incus-ops.io"

// slowSlotRetry is how soon work denied a slow-import slot retries.
// Keep this well below ordinary reconcile budgets so a freed slot is claimed
// promptly without parking an ordinary worker while waiting.
const slowSlotRetry = 100 * time.Millisecond

var (
	errDependency        = errors.New("dependency is not ready")
	errBinding           = errors.New("secret binding is not ready")
	errRevoked           = errors.New("secret launch revoked")
	errPaused            = errors.New("native writes are paused")
	errManagementStorage = errors.New("workload references management storage")
)

type actionStatus struct {
	Revision                journal.Revision
	Ready                   bool
	Retained                bool
	Reason                  string
	Observed                uint64
	AdoptionApproval        journal.Digest
	RebuildApproval         journal.Digest
	RebuildFrom, RebuildTo  string
	JournalRecoveryApproval journal.Digest
	JournalRecoverable      int
	Recovery                reconcile.RecoveryStatus
	Collection              fileCollectionStatus
	// Configuration is the delivery evidence of a running bound instance.
	// It is replaced as a whole and never mutated.
	Configuration *deploymentstatus.ConfigurationDelivery
}

func (s actionStatus) DeepCopy() actionStatus { return s }

type statusExtension struct{}

func (statusExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: statusType, DefaultNamespace: observer.Namespace}
}

type statusResource = typed.Resource[actionStatus, statusExtension]

type workQueue struct {
	// imageCauses holds the last logged image import failure per resource,
	// so a retried import logs its cause once and again only when it changes.
	imageCauses         sync.Map
	fileOperations      sync.RWMutex
	keyLocks            keyLocker
	slowOnce            sync.Once
	slowSlots           *capacityGate
	ordinaryConcurrency uint
	slowConcurrency     uint
	handlers            map[targetKind]nativeHandler
	filePools           []string
	// native is the standalone writer. In cluster mode it is the original
	// member's writer for project-wide objects and management roles, or nil
	// without an original member; node and record work uses members.
	native *incusapi.Writer
	// members routes node and record work by member in cluster mode.
	members            *memberDispatch
	controller         uuid.UUID
	managementIdentity string
	statusDirectory    string
	st                 state.State
	store              *journal.Journal
	applier            *reconcile.Applier
	stager             bindingStager
	launch             *boundLauncher
	// brokers are the member brokers of a cluster with the internal issuer.
	brokers                  *memberBrokers
	retainer                 *reconcile.Applier
	pruner                   *reconcile.Applier
	adopter                  *reconcile.Applier
	adoptionApprovals        []journal.Digest
	recoverer                *reconcile.Applier
	journalRecoveryApprovals []journal.Digest
	recoveryMu               sync.Mutex
	apply                    bool
	project                  string
	metrics                  *telemetry.Reconcile
}

func (q *workQueue) Name() string { return "ResourceReconciler" }

func (q *workQueue) Settings() controller.QSettings {
	ordinary := q.ordinaryConcurrency
	if ordinary == 0 {
		ordinary = defaultOrdinaryConcurrency
	}
	slow := q.slowConcurrency
	if slow == 0 {
		slow = defaultSlowConcurrency
	}
	_ = q.slowGate()
	settings := controller.QSettings{
		Concurrency: optional.Some(ordinary + slow),
		Inputs:      []controller.Input{{Namespace: observer.Namespace, Type: intentType, Kind: controller.InputQPrimary}},
		Outputs:     []controller.Output{{Type: statusType, Kind: controller.OutputExclusive}},
	}
	for _, kind := range []resource.Type{
		sourceType, observer.InstanceType, observer.VolumeType, observer.ProfileType, observer.NetworkType, observer.CoverageType, statusType, brokerPolicyType, memberBrokerType,
	} {
		settings.Inputs = append(settings.Inputs, controller.Input{Namespace: observer.Namespace, Type: kind, Kind: controller.InputQMapped})
	}
	return settings
}

func (q *workQueue) MapInput(ctx context.Context, _ *zap.Logger, _ controller.QRuntime,
	input controller.ReducedResourceMetadata,
) ([]resource.Pointer, error) {
	active, err := readSource(ctx, q.st)
	if state.IsNotFoundError(err) || (err == nil && active.graph == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var mapped []resource.Pointer
	inputKind := input.Type()
	if inputKind == brokerPolicyType {
		for id, node := range active.graph.nodes {
			if (node.binding != nil && q.launch != nil) || (node.instance != nil && node.instance.Spec.RegistryTarget != nil) {
				mapped = append(mapped, metadata(intentType, id))
			}
		}
		return mapped, nil
	}
	if inputKind == memberBrokerType {
		// A member broker's progress concerns only its member's workloads.
		for id, node := range active.graph.nodes {
			if node.binding != nil && node.memberID() == input.ID() {
				mapped = append(mapped, metadata(intentType, id))
			}
		}
		return mapped, nil
	}
	if inputKind != sourceType {
		for _, id := range active.graph.routes[eventKey{inputKind, input.ID()}] {
			mapped = append(mapped, metadata(intentType, id))
		}
		// A removed manifest has no current graph route. Its retention is
		// scheduled on snapshot change and retried below on authority loss.
		return mapped, nil
	}
	if q.apply && q.native != nil {
		mapped = append(mapped, metadata(intentType, fileProjectionGC))
	}
	for id := range active.graph.nodes {
		mapped = append(mapped, metadata(intentType, id))
	}
	entries, err := q.store.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		id := nativeID(entry.Key)
		if _, desired := active.graph.nodes[id]; !desired && entry.Key.Project == q.project &&
			retirableEntry(entry) {
			mapped = append(mapped, metadata(intentType, id))
		}
	}
	return mapped, nil
}

func (q *workQueue) Reconcile(ctx context.Context, logger *zap.Logger, rt controller.QRuntime, input resource.Pointer) (resultErr error) {
	started := time.Now()
	attempted, ready := false, false
	defer func() { q.metrics.Attempt(started, ready && resultErr == nil, attempted || resultErr != nil) }()
	active, err := readSource(ctx, q.st)
	if state.IsNotFoundError(err) || (err == nil && active.graph == nil) {
		return nil
	}
	if err != nil {
		return err
	}
	id := input.ID()
	releaseKey := q.keyLocks.Lock(id)
	defer releaseKey()

	target := classifyTarget(id, active)
	if target.kind == targetFileCollection {
		q.fileOperations.Lock()
		defer q.fileOperations.Unlock()
		collection, err := q.collectFiles(ctx, active)
		attempted, ready = true, err == nil
		item := typed.NewResource[actionStatus, statusExtension](metadata(statusType, id), actionStatus{})
		if publishErr := rt.Modify(ctx, item, func(value resource.Resource) error {
			*value.(*statusResource).TypedSpec() = actionStatus{Revision: active.Revision, Collection: collection}
			return nil
		}); publishErr != nil {
			return publishErr
		}
		if err != nil || collection.Reason == "recovery_required" {
			return controller.NewRequeueInterval(10 * time.Second)
		}
		return nil
	}

	if q.needsSlowSlot(ctx, target) {
		releaseSlow, ok := q.slowGate().TryAcquire()
		if !ok {
			// Retry soon so a freed slow slot is claimed without waiting out a
			// multi-second timer; keep non-blocking so ordinary work stays free.
			return controller.NewRequeueInterval(slowSlotRetry)
		}
		defer releaseSlow()
	}

	q.fileOperations.RLock()
	defer q.fileOperations.RUnlock()

	handler := q.handlerFor(target.kind)
	if handler == nil {
		return nil
	}
	outcome := handler(ctx, target, active)
	attempted = outcome.attempted
	result := outcome.status
	err = outcome.err
	if err != nil {
		if result.Reason == "" {
			result.Reason = statusReason(err)
		}
		q.logImageCause(logger, id, err)
		var recovery *reconcile.RecoveryError
		if errors.As(err, &recovery) {
			result.Recovery = recovery.Status()
		}
		var approval *reconcile.RebuildApprovalRequired
		if errors.As(err, &approval) {
			result.RebuildApproval = approval.Confirmation
			result.RebuildFrom, result.RebuildTo = approval.From, approval.To
		}
	}
	ready = err == nil
	if result.Ready || result.Retained || result.Reason != "" {
		item := typed.NewResource[actionStatus, statusExtension](metadata(statusType, id), actionStatus{})
		if publishErr := rt.Modify(ctx, item, func(value resource.Resource) error {
			current := value.(*statusResource).TypedSpec()
			if keepAppliedStatus(*current, result, err) {
				// The pass still collected fresh delivery evidence.
				current.Configuration = result.Configuration
				return nil
			}
			*current = result
			return nil
		}); publishErr != nil {
			return publishErr
		}
	}
	if errors.Is(err, errMemberUnavailable) {
		// Only this member's work waits for it to come back.
		return controller.NewRequeueInterval(10 * time.Second)
	}
	if errors.Is(err, errMemberRejected) || errors.Is(err, errMemberLaunch) || errors.Is(err, errMemberImage) {
		// Retrying does not change the enrollment or what the member lacks.
		return nil
	}
	if err != nil && (!errors.Is(err, errBinding) || q.launch != nil || q.brokers != nil) && !errors.Is(err, errPaused) &&
		!errors.Is(err, errRevoked) && !errors.Is(err, journal.ErrRestartDisabled) && !errors.Is(err, reconcile.ErrAdoptionApproval) &&
		!errors.Is(err, reconcile.ErrJournalRecoveryApproval) {
		return controller.NewRequeueInterval(3 * time.Second)
	}
	return nil
}

// keepAppliedStatus reports whether a pass that could not run keeps the
// resource's applied status. A guard or journal conflict means another
// writer moved first (a material delivery, a refresh, a newer source tick);
// a pending dependency means a prerequisite read did not answer in time.
// Either way the pass is retried. The resource stays applied at the same
// revision, and readback still compares it against the native state.
func keepAppliedStatus(current, next actionStatus, err error) bool {
	transient := errors.Is(err, reconcile.ErrGuard) || errors.Is(err, journal.ErrStale) || errors.Is(err, errDependency)
	return transient && current.Ready && current.Revision == next.Revision
}

func (q *workQueue) retain(ctx context.Context, id resource.ID, rev journal.Revision) (bool, error) {
	items, err := q.store.List(ctx)
	if err != nil {
		return false, err
	}
	for _, entry := range items {
		if entry.Key.Project == q.project && nativeID(entry.Key) == id && retirableEntry(entry) {
			active, err := readSource(ctx, q.st)
			if err != nil || active.Revision != rev || !active.mayRetire(entry.Key) {
				return false, reconcile.ErrGuard
			}
			if finalized, err := q.finalizeRetiredInstance(ctx, entry, rev); finalized || err != nil {
				return false, err
			}
			if entry.Applied == nil && entry.Pending == nil {
				return false, nil
			}
			// Publish retirement independently of Delete admission. Recovery
			// of a submitted deletion uses the acknowledgement obtained before it.
			if entry.Launch != nil && entry.Pending == nil && (entry.Applied == nil || !entry.Applied.Retained) {
				if _, err := q.revokeBound(ctx, entry.Key, rev, false); err != nil {
					return false, err
				}
			}
			if handled, err := q.prune(ctx, entry, rev); handled || err != nil {
				return false, err
			}
			if entry.Applied != nil && entry.Applied.Retained && entry.Pending == nil {
				return true, nil
			}
			if settled, err := q.settleRetired(ctx, entry, rev); settled || err != nil {
				if err == nil && settled && entry.Key.Kind == manifest.InstanceKind {
					current, readErr := q.store.Get(ctx, entry.Key)
					if readErr != nil {
						return false, readErr
					}
					if finalized, finalizeErr := q.finalizeRetiredInstance(ctx, current, rev); finalized || finalizeErr != nil {
						return false, finalizeErr
					}
				}
				return settled, err
			}
			if entry.Pending != nil {
				if _, err := q.revokeBound(ctx, entry.Key, rev, false); err != nil {
					return false, err
				}
			}
			retainer, err := q.on(ctx, q.retainer, entryMember(entry))
			if err != nil {
				return false, err
			}
			err = retainer.Retain(ctx, entry.Key, rev)
			return err == nil, err
		}
	}
	return false, nil
}

func (q *workQueue) guard(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	return q.authorize(ctx, key, rev, reconcileResource)
}

func (q *workQueue) stageGuard(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	return q.authorize(ctx, key, rev, stageInstance)
}

func (q *workQueue) retainGuard(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	return q.authorize(ctx, key, rev, retainResource)
}

func (q *workQueue) adoptGuard(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	return q.authorize(ctx, key, rev, adoptResource)
}

func (q *workQueue) recoverGuard(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	return q.authorize(ctx, key, rev, recoverResource)
}

type admission uint8

const (
	reconcileResource admission = iota
	stageInstance
	retainResource
	adoptResource
	recoverResource
	updateManagementLimits
)

func (q *workQueue) authorize(ctx context.Context, key manifest.Identity, rev journal.Revision, intended admission) error {
	if !q.apply && intended != adoptResource && intended != recoverResource {
		return errPaused
	}
	if manifest.ManagementName(key.Name) && intended != updateManagementLimits {
		return errManagementStorage
	}
	active, err := readSource(ctx, q.st)
	if err != nil || !active.usable() || active.Revision != rev {
		return reconcile.ErrGuard
	}
	switch intended {
	case reconcileResource, stageInstance:
	case retainResource:
		if !active.mayRetire(key) {
			return reconcile.ErrGuard
		}
	default:
		if !active.Fresh {
			return reconcile.ErrGuard
		}
	}
	if active.graph.managementPending() || active.graph.managementRole(key) != (intended == updateManagementLimits) {
		return errManagementUnavailable
	}
	if target, known := q.observationOf(ctx, active.graph, key); !known || !q.covered(ctx, target.Scope) {
		return reconcile.ErrGuard
	}
	n, desired := active.graph.nodes[nativeID(key)]
	if intended == updateManagementLimits {
		if !desired || n.instance == nil {
			return reconcile.ErrGuard
		}
		return nil
	}
	if intended == retainResource && !desired {
		return nil
	}
	if !desired || intended == retainResource {
		return reconcile.ErrGuard
	}
	// Native checks of the node read through its own member. A member that
	// is unavailable or rejected fails the guard for its nodes only.
	native, err := q.writerOn(ctx, n.memberID())
	if q.clustered() && err != nil {
		return err
	}
	if layout := active.graph.incusOps; layout != nil && key.Kind == manifest.InstanceKind &&
		layout.Spec.AuthorizesScrapeConsumer(key.Name) {
		if native == nil {
			return errManagementStorage
		}
		if err := native.VerifyScrapeDiscoveryVolume(ctx, active.graph.launch.Pool, q.controller, key.Name); err != nil {
			return errDependency
		}
	}
	if layout := active.graph.incusOps; layout != nil && layout.Spec.StatusConsumer != nil && key.Kind == manifest.InstanceKind &&
		key.Name == layout.Spec.StatusConsumer.Name {
		if native == nil || !native.SupportsDeploymentStatusMount() {
			return errManagementStorage
		}
		dir, err := os.Lstat(q.statusDirectory)
		if err != nil || !dir.IsDir() {
			return errDependency
		}
	}
	if n.instance != nil && n.instance.Spec.NetworkRef != nil {
		if native == nil || !native.NetworkUsable(ctx, n.instance.Spec.NetworkRef.Name) {
			return incusapi.ErrManagedNetwork
		}
	}
	if intended == adoptResource || intended == recoverResource {
		return nil
	}
	if n.config != nil && len(n.config.IngressNetworks) > 0 {
		if native == nil {
			return errDependency
		}
		if err := verifyIngressRequirements(ctx, native, n.config.IngressNetworks); err != nil {
			return errors.Join(errDependency, err)
		}
	}
	if intended == stageInstance {
		if n.binding == nil || n.binding.Provider != policy.Doppler {
			return errBinding
		}
	} else if key.Kind == manifest.InstanceKind {
		bound, err := q.store.BoundInstance(ctx, key)
		if err != nil {
			return reconcile.ErrGuard
		}
		if bound {
			return errBinding
		}
	}
	if err := q.checkPools(ctx, native, n); err != nil {
		return err
	}
	if n.bound && intended != stageInstance {
		return errBinding
	}
	for _, dep := range n.requires {
		if !q.covered(ctx, dep.Scope) {
			return errDependency
		}
		live, err := q.st.Get(ctx, dep.Pointer())
		if err != nil {
			return errDependency
		}
		if dep.Kind == observer.ProfileType {
			profile, ok := live.(*observer.ObservedProfile)
			if !ok {
				return errDependency
			}
			if active.graph.protectedProfile(profile.TypedSpec()) {
				return errManagementStorage
			}
			continue
		}
		id, native := dependencyID(dep)
		if !native {
			continue
		}
		if active.graph.inclusion.Protects(manifest.Identity{Kind: manifest.StorageVolumeKind,
			Project: dep.Scope.Project, Name: dep.Name}) && dep.Kind == observer.VolumeType {
			return errDependency
		}
		if _, declared := active.graph.nodes[id]; declared {
			action, err := q.st.Get(ctx, metadata(statusType, id))
			if err != nil {
				return errDependency
			}
			status := action.(*statusResource).TypedSpec()
			if !status.Ready || status.Revision != rev || status.Observed != live.Metadata().Version().Value() {
				return errDependency
			}
		}
	}
	return nil
}

// observationOf resolves key's observation through the graph and, for an
// instance outside it, the member its journal operation was pinned to.
func (q *workQueue) observationOf(ctx context.Context, g *graph, key manifest.Identity) (observer.Key, bool) {
	return g.observationOf(key, func() string {
		if q.store == nil {
			return ""
		}
		entry, err := q.store.Get(ctx, key)
		if err != nil {
			return ""
		}
		return recordedMember(entry)
	})
}

func (q *workQueue) covered(ctx context.Context, scope observer.Scope) bool {
	value, err := q.st.Get(ctx, scope.CoveragePointer())
	if err != nil {
		return false
	}
	coverage := value.(*observer.Coverage).TypedSpec()
	return coverage.Scope == scope && coverage.Connected && coverage.Complete
}

// logImageCause names why a native image could not be staged. The status
// carries one reason code for a wrong architecture, a registry failure and a
// timeout alike. The error holds registry names and architectures, no secret.
func (q *workQueue) logImageCause(logger *zap.Logger, id resource.ID, err error) {
	if logger == nil || (!errors.Is(err, incusapi.ErrOCIImage) && !errors.Is(err, incusapi.ErrDiskImage)) {
		return
	}
	cause := err.Error()
	if previous, logged := q.imageCauses.Swap(id, cause); logged && previous == cause {
		return
	}
	logger.Warn("image import failed", zap.String("resource", id), zap.Error(err))
}

func statusReason(err error) string {
	switch {
	case errors.Is(err, errMemberUnavailable):
		return "member_unavailable"
	case errors.Is(err, errMemberRejected):
		return "member_rejected"
	case errors.Is(err, errMemberLaunch):
		return "member_launch_unavailable"
	case errors.Is(err, errMemberBroker):
		return "member_broker_pending"
	case errors.Is(err, errMemberImage):
		return "member_image_unavailable"
	case errors.Is(err, errManagementUnavailable):
		return "management_handoff_unavailable"
	case errors.Is(err, incusapi.ErrManagedProject):
		return "project_unavailable"
	case errors.Is(err, incusapi.ErrManagedNetwork):
		return "network_unavailable"
	case errors.Is(err, reconcile.ErrNetworkChange):
		return "network_change_requires_migration"
	case errors.Is(err, incusapi.ErrManagedPool):
		return "pool_unavailable"
	case errors.Is(err, reconcile.ErrFileUpdatePending):
		return "file_update_pending"
	case errors.Is(err, reconcile.ErrLiveFileUpdate):
		return "live_file_update_unsupported"
	case errors.Is(err, reconcile.ErrFileMountConflict):
		return "file_mount_conflict"
	case errors.Is(err, incusapi.ErrFileProjection):
		return "file_projection_unavailable"
	case errors.Is(err, reconcile.ErrAdoptionApproval):
		return "adoption_approval_required"
	case errors.Is(err, reconcile.ErrAdoptionUnavailable):
		return "adoption_unavailable"
	case errors.Is(err, reconcile.ErrJournalRecoveryApproval):
		return "journal_recovery_approval_required"
	case errors.Is(err, reconcile.ErrJournalRecoveryUnavailable):
		return "journal_recovery_unavailable"
	case errors.Is(err, reconcile.ErrBindingRestartDisabled):
		return "secret_binding_restart_disabled"
	case errors.Is(err, journal.ErrRestartDisabled):
		return "crash_restart_disabled"
	case errors.Is(err, journal.ErrRestartBackoff):
		return "crash_restart_backoff"
	case errors.Is(err, reconcile.ErrStartExited):
		return "instance_exited_after_start"
	case errors.Is(err, errPaused):
		return "apply_paused"
	case errors.Is(err, errBinding):
		return "secret_binding_pending"
	case errors.Is(err, errRevoked):
		return "secret_binding_revoked"
	case errors.Is(err, reconcile.ErrLaunchVolumes):
		return "secret_launch_volumes_unavailable"
	case errors.Is(err, reconcile.ErrLaunchFile):
		return "secret_launch_contract_unavailable"
	case errors.Is(err, reconcile.ErrLaunchMount):
		return "secret_launch_mount_unavailable"
	case errors.Is(err, reconcile.ErrLaunch):
		return "secret_launch_unavailable"
	case errors.Is(err, errManagementStorage):
		return "management_storage_protected"
	case errors.Is(err, errDependency):
		return "dependency_pending"
	case errors.Is(err, errBinding):
		// Policy acknowledgement or delivered material is missing.
		return "secret_binding_not_ready"
	case errors.Is(err, reconcile.ErrGuard), errors.Is(err, journal.ErrStale):
		return "authority_unavailable"
	case errors.Is(err, reconcile.ErrNameConflict):
		return "name_conflict"
	case errors.Is(err, journal.ErrOwnership):
		return "ownership_conflict"
	case errors.Is(err, incusapi.ErrRebuildSnapshots):
		return "image_rebuild_snapshots_present"
	case errors.Is(err, journal.ErrPending), errors.Is(err, reconcile.ErrRecovery), errors.Is(err, journal.ErrUncertain), errors.Is(err, reconcile.ErrOperation):
		return "recovery_required"
	case errors.Is(err, incusapi.ErrOCIImage), errors.Is(err, incusapi.ErrDiskImage):
		return "image_import_unavailable"
	case errors.Is(err, reconcile.ErrImageChanged):
		return "image_update_pending"
	default:
		return "apply_blocked"
	}
}

// Empty instance entries can remain after a completed prune or recovery.
func retirableEntry(entry journal.Entry) bool {
	return entry.Pending != nil || entry.Applied != nil || entry.Key.Kind == manifest.InstanceKind
}

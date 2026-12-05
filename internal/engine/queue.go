package engine

import (
	"context"
	"errors"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/gen/optional"
	"go.uber.org/zap"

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

var (
	errDependency        = errors.New("dependency is not ready")
	errBinding           = errors.New("secret binding is not ready")
	errRevoked           = errors.New("secret launch revoked")
	errPaused            = errors.New("native writes are paused")
	errManagementStorage = errors.New("workload references management storage")
)

type actionStatus struct {
	Revision               journal.Revision
	Ready                  bool
	Retained               bool
	Reason                 string
	Observed               uint64
	AdoptionApproval       journal.Digest
	RebuildApproval        journal.Digest
	RebuildFrom, RebuildTo string
	Recovery               reconcile.RecoveryStatus
}

func (s actionStatus) DeepCopy() actionStatus { return s }

type statusExtension struct{}

func (statusExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: statusType, DefaultNamespace: observer.Namespace}
}

type statusResource = typed.Resource[actionStatus, statusExtension]

type workQueue struct {
	st                state.State
	store             *journal.Journal
	applier           *reconcile.Applier
	stager            bindingStager
	launch            *boundLauncher
	retainer          *reconcile.Applier
	adopter           *reconcile.Applier
	adoptionApprovals []journal.Digest
	apply             bool
	project           string
	metrics           *telemetry.Reconcile
}

func (q *workQueue) Name() string { return "ResourceReconciler" }

func (q *workQueue) Settings() controller.QSettings {
	settings := controller.QSettings{
		Concurrency: optional.Some(uint(2)),
		Inputs:      []controller.Input{{Namespace: observer.Namespace, Type: intentType, Kind: controller.InputQPrimary}},
		Outputs:     []controller.Output{{Type: statusType, Kind: controller.OutputExclusive}},
	}
	for _, kind := range []resource.Type{
		sourceType, observer.InstanceType, observer.VolumeType, observer.ProfileType, observer.CoverageType, statusType, brokerPolicyType,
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
			if node.binding != nil && q.launch != nil {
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
			(entry.Pending != nil || (entry.Applied != nil && !entry.Applied.Retained)) {
			mapped = append(mapped, metadata(intentType, id))
		}
	}
	return mapped, nil
}

func (q *workQueue) Reconcile(ctx context.Context, _ *zap.Logger, rt controller.QRuntime, input resource.Pointer) (resultErr error) {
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
	n, desired := active.graph.nodes[id]
	result := actionStatus{Revision: active.Revision}
	if !active.Fresh {
		result.Reason = "source_unverified"
	} else if !desired {
		attempted = true
		result.Retained, err = q.retain(ctx, id, active.Revision)
	} else {
		attempted = true
		// Identify the COSI observation that triggered this attempt. If
		// reconciliation races a later event, dependents wait for its pass.
		if seen, readErr := q.st.Get(ctx, observation(n.key).Pointer()); readErr == nil {
			result.Observed = seen.Metadata().Version().Value()
		}
		switch {
		case q.adopter != nil:
			target := reconcile.Adoption{Key: n.key, Instance: n.instance, Volume: n.volume, Bound: n.bound || n.binding != nil}
			result.AdoptionApproval, err = q.adopter.Adopt(ctx, target, active.Revision, q.adoptionApprovals)
		case n.binding != nil && q.stager != nil:
			err = q.reconcileBound(ctx, n, active.Revision)
		case n.instance != nil:
			var revoked bool
			revoked, err = q.revokeBound(ctx, n.key, active.Revision)
			if err == nil && revoked {
				err = errRevoked
			} else if err == nil {
				err = q.applier.Instance(ctx, *n.instance, active.Revision)
			}
		case n.volume != nil:
			err = q.applier.Volume(ctx, *n.volume, active.Revision)
		}
		result.Ready = err == nil
	}
	if err != nil {
		result.Reason = statusReason(err)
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
			*value.(*statusResource).TypedSpec() = result
			return nil
		}); publishErr != nil {
			return publishErr
		}
	}
	if err != nil && (!errors.Is(err, errBinding) || q.launch != nil) && !errors.Is(err, errPaused) &&
		!errors.Is(err, errRevoked) && !errors.Is(err, reconcile.ErrAdoptionApproval) {
		return controller.NewRequeueInterval(3 * time.Second)
	}
	return nil
}

func (q *workQueue) retain(ctx context.Context, id resource.ID, rev journal.Revision) (bool, error) {
	items, err := q.store.List(ctx)
	if err != nil {
		return false, err
	}
	for _, entry := range items {
		if entry.Key.Project == q.project && nativeID(entry.Key) == id && (entry.Pending != nil || entry.Applied != nil) {
			if _, err := q.revokeBound(ctx, entry.Key, rev); err != nil {
				return false, err
			}
			err := q.retainer.Retain(ctx, entry.Key, rev)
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

type admission uint8

const (
	reconcileResource admission = iota
	stageInstance
	retainResource
	adoptResource
)

func (q *workQueue) authorize(ctx context.Context, key manifest.Identity, rev journal.Revision, intended admission) error {
	if !q.apply && intended != adoptResource {
		return errPaused
	}
	if manifest.ManagementName(key.Name) {
		return errManagementStorage
	}
	active, err := readSource(ctx, q.st)
	if err != nil || !active.Fresh || active.Revision != rev || active.graph == nil {
		return reconcile.ErrGuard
	}
	if !q.covered(ctx, observation(key).Scope) {
		return reconcile.ErrGuard
	}
	n, desired := active.graph.nodes[nativeID(key)]
	if intended == retainResource && !desired {
		return nil
	}
	if !desired || intended == retainResource {
		return reconcile.ErrGuard
	}
	if intended == adoptResource {
		return nil
	}
	if intended == stageInstance {
		if n.binding == nil || n.binding.Spec.Provider != policy.Doppler {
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
		dependencyKind := manifest.InstanceKind
		switch dep.Kind {
		case observer.ProfileType:
			profile, ok := live.(*observer.ObservedProfile)
			if !ok {
				return errDependency
			}
			if active.graph.protectedProfile(profile.TypedSpec()) {
				return errManagementStorage
			}
			continue
		case observer.VolumeType:
			dependencyKind = manifest.StorageVolumeKind
		}
		id := nativeID(manifest.Identity{Kind: dependencyKind, Project: dep.Project, Pool: dep.Pool, Name: dep.Name})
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

func (q *workQueue) covered(ctx context.Context, scope observer.Scope) bool {
	value, err := q.st.Get(ctx, scope.CoveragePointer())
	if err != nil {
		return false
	}
	coverage := value.(*observer.Coverage).TypedSpec()
	return coverage.Scope == scope && coverage.Connected && coverage.Complete
}

func statusReason(err error) string {
	switch {
	case errors.Is(err, reconcile.ErrAdoptionApproval):
		return "adoption_approval_required"
	case errors.Is(err, reconcile.ErrAdoptionUnavailable):
		return "adoption_unavailable"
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
	case errors.Is(err, reconcile.ErrGuard), errors.Is(err, journal.ErrStale):
		return "authority_unavailable"
	case errors.Is(err, journal.ErrOwnership):
		return "ownership_conflict"
	case errors.Is(err, incusapi.ErrRebuildSnapshots):
		return "image_rebuild_snapshots_present"
	case errors.Is(err, incusapi.ErrOCIImage):
		return "image_import_unavailable"
	case errors.Is(err, reconcile.ErrImageChanged):
		return "image_update_pending"
	case errors.Is(err, journal.ErrPending), errors.Is(err, reconcile.ErrRecovery), errors.Is(err, journal.ErrUncertain), errors.Is(err, reconcile.ErrOperation):
		return "recovery_required"
	default:
		return "apply_blocked"
	}
}

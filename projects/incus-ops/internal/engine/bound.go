package engine

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

type bindingStager interface {
	StageInstance(context.Context, manifest.Instance, journal.Revision) error
	Recover(context.Context, manifest.Identity, journal.Revision) (journal.Entry, error)
}

type boundLauncher struct {
	native          *incusapi.Writer
	volumes         *reconcile.LaunchVolumes
	rpc             *brokercontrol.Client
	epoch           uuid.UUID
	options         reconcile.Options
	instanceMissing func(context.Context, string) (bool, error)
	// material is set when the reconciler delivers workload material itself;
	// a start is then fenced on the broker holding the issued generation.
	material *materialDelivery
}

func (q *workQueue) reconcileBound(ctx context.Context, n node, rev journal.Revision) error {
	if !q.onOriginal(n) {
		return errMemberLaunch
	}
	stager, err := q.stagerOn(ctx, n.memberID())
	if err != nil {
		return err
	}
	entry, err := q.store.Get(ctx, n.key)
	if err != nil {
		return err
	}
	if q.launch == nil && entry.Applied != nil && !entry.Applied.Retained {
		return errBinding
	}
	missingBound := false
	if entry.Pending != nil {
		// Pending work belongs to the old grant. Journal recovery only
		// verifies its result, while a new grant still fences all writes.
		if _, err := stager.Recover(ctx, n.key, rev); err != nil {
			return err
		}
		entry, err = q.store.Get(ctx, n.key)
		if err != nil {
			return err
		}
	}
	if entry.Launch != nil && entry.Applied != nil && !entry.Applied.Retained && entry.Pending == nil && q.launch != nil {
		if err := q.recoverMissingBound(ctx, n, rev, *entry.Applied, *entry.Launch); err != nil {
			return err
		}
		entry, err = q.store.Get(ctx, n.key)
		if err != nil {
			return err
		}
		missingBound = entry.Applied == nil && entry.Launch == nil
	}
	if entry.Launch == nil || (entry.Applied != nil && entry.Applied.Retained) || missingBound {
		if err := stager.StageInstance(ctx, *n.instance, rev); err != nil {
			return err
		}
	}
	if q.launch == nil {
		return errBinding
	}
	if err := q.stageGuard(ctx, n.key, rev); err != nil {
		return err
	}
	grant, publication, err := q.readyGrant(ctx, n, rev)
	if err != nil {
		return err
	}
	guard := func(ctx context.Context, key manifest.Identity, active journal.Revision) error {
		if key != n.key || active != rev {
			return reconcile.ErrGuard
		}
		if err := q.stageGuard(ctx, key, active); err != nil {
			return err
		}
		current, _, err := q.readyGrant(ctx, n, active)
		if err != nil || current.ID != grant.ID || current.ResourceID != grant.ResourceID {
			return errBinding
		}
		return nil
	}
	applier, err := q.launchApplier(ctx, n.memberID(), guard)
	if err != nil {
		return err
	}
	n, err = q.withFiles(ctx, n, rev, stageInstance)
	if err != nil {
		return err
	}
	var refresh *reconcile.BoundRefresh
	if grant.RefreshInterval > 0 || (n.binding != nil && len(n.binding.StaticTreeFiles)+len(n.binding.LiveTreeRoots) > 0) {
		refresh = &reconcile.BoundRefresh{}
		if n.binding != nil {
			// Live roots are passed even without static siblings left, so
			// that removing the last one is still compared.
			refresh.StaticTreeFiles, refresh.LiveTreeRoots = n.binding.StaticTreeFiles, n.binding.LiveTreeRoots
		}
		if grant.RefreshInterval > 0 {
			manager := secretRefreshControl{rpc: q.launch.rpc, store: q.store, source: rev, binding: grant.ID, revision: publication, liveOnly: liveOnly(grant)}
			refresh.BeforeStart = manager.prepare
			refresh.Changed, refresh.Consume, refresh.LiveApplied = manager.changed, manager.consume, manager.liveApplied
		}
	}
	return applier.WithLiveFiles(n.liveFileDevices()).BoundInstance(ctx, *n.instance, rev, q.launch.volumes, grant, publication, refresh)
}

func (q *workQueue) readyGrant(ctx context.Context, n node, rev journal.Revision) (policy.Binding, policy.Revision, error) {
	prepared, err := q.store.PreparedPolicy(ctx, q.launch.epoch)
	if err != nil || prepared.Source != rev {
		return policy.Binding{}, policy.Revision{}, errBinding
	}
	snapshot, err := policy.DecodeBundle(prepared.Data)
	if err != nil || snapshot.Revision != prepared.Revision {
		return policy.Binding{}, policy.Revision{}, errBinding
	}
	ack, err := readBrokerAck(ctx, q.launch.rpc, prepared.Revision)
	if err != nil {
		return policy.Binding{}, policy.Revision{}, errBinding
	}
	for _, binding := range snapshot.Bundle.Bindings {
		if binding.Project == n.key.Project && binding.Instance == n.key.Name && binding.Provider == n.binding.Provider &&
			maps.Equal(n.binding.Env, binding.Env) && maps.Equal(n.binding.Files, binding.Files) &&
			maps.Equal(n.binding.FileActivations, binding.FileActivations) &&
			slices.Equal(n.binding.MountRoots, binding.MountRoots) &&
			sameOutputSelectors(binding.Outputs, n.binding.Outputs) &&
			ack.Confirm(prepared.Revision, binding.ID, time.Now(), brokerAckMaxAge) == nil {
			if q.launch.material != nil {
				if err := q.launch.material.confirm(ctx, q.launch.rpc, prepared.Revision, binding); err != nil {
					return policy.Binding{}, policy.Revision{}, err
				}
			}
			return binding, prepared.Revision, nil
		}
	}
	return policy.Binding{}, policy.Revision{}, errBinding
}

func (q *workQueue) revokeBound(ctx context.Context, key manifest.Identity, rev journal.Revision, stopUnlaunched bool) (bool, error) {
	if q.launch == nil || key.Kind != manifest.InstanceKind || manifest.ManagementName(key.Name) {
		return false, nil
	}
	entry, err := q.store.Get(ctx, key)
	if err != nil {
		return false, err
	}
	if entry.Launch == nil {
		if !stopUnlaunched {
			return false, nil
		}
		bound, err := q.store.BoundInstance(ctx, key)
		if err != nil || !bound {
			return false, err
		}
	}
	// Only the original member's broker can acknowledge the revocation.
	member := q.recordMember(ctx, entry)
	if !q.originalMember(member) {
		return true, errMemberLaunch
	}
	guard := func(ctx context.Context, requested manifest.Identity, active journal.Revision) error {
		if requested != key || active != rev || !q.apply {
			return reconcile.ErrGuard
		}
		source, err := readSource(ctx, q.st)
		if err != nil || !source.Fresh || source.Revision != active || source.graph == nil {
			return reconcile.ErrGuard
		}
		if target, known := q.observationOf(ctx, source.graph, key); !known || !q.covered(ctx, target.Scope) {
			return reconcile.ErrGuard
		}
		if n, desired := source.graph.nodes[nativeID(key)]; desired && n.binding != nil {
			return reconcile.ErrGuard
		}
		prepared, err := q.store.PreparedPolicy(ctx, q.launch.epoch)
		if err != nil || prepared.Source != active {
			return errBinding
		}
		snapshot, err := policy.DecodeBundle(prepared.Data)
		if err != nil || snapshot.Revision != prepared.Revision {
			return errBinding
		}
		ack, err := readBrokerAck(ctx, q.launch.rpc, prepared.Revision)
		if err != nil || !ack.Current(prepared.Revision, time.Now(), brokerAckMaxAge) {
			return errBinding
		}
		for _, binding := range snapshot.Bundle.Bindings {
			if binding.Project == key.Project && binding.Instance == key.Name {
				return errBinding
			}
		}
		return nil
	}
	applier, err := q.launchApplier(ctx, member, guard)
	if err != nil {
		return true, err
	}
	return true, applier.RevokeBound(ctx, key, rev)
}

// launchApplier is the launcher's applier for one member's instance, bound
// to that member in cluster mode.
func (q *workQueue) launchApplier(ctx context.Context, member string, guard reconcile.Guard) (*reconcile.Applier, error) {
	applier, err := reconcile.New(q.launch.native, q.store, guard, q.launch.options)
	if err != nil {
		return nil, err
	}
	return q.on(ctx, applier, member)
}

// recoverMissingBound detects a Doppler-bound instance that was deleted
// out-of-band in Incus (404 Not Found) and clears its dead applied/launch
// records once the broker has acknowledged revocation of the old binding.
func (q *workQueue) recoverMissingBound(ctx context.Context, n node, rev journal.Revision, applied journal.Applied, launch journal.Launch) error {
	var missing bool
	var err error
	if q.launch.instanceMissing != nil {
		missing, err = q.launch.instanceMissing(ctx, n.key.Name)
	} else if q.launch.native != nil {
		_, _, getErr := q.launch.native.GetInstance(ctx, n.key.Name)
		if getErr != nil {
			if api.StatusErrorCheck(getErr, http.StatusNotFound) {
				missing = true
			} else {
				err = getErr
			}
		}
	}
	if err != nil || !missing {
		return err
	}
	prepared, err := q.store.PreparedPolicy(ctx, q.launch.epoch)
	if err != nil || prepared.Source != rev {
		return errBinding
	}
	ack, err := readBrokerAck(ctx, q.launch.rpc, prepared.Revision)
	if err != nil {
		return errBinding
	}
	if err := q.store.ResetMissingBoundInstance(ctx, n.key, rev, applied, launch, ack, brokerAckMaxAge); err != nil {
		if err == journal.ErrPending {
			return errBinding
		}
		return err
	}
	return nil
}

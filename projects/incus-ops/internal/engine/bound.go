package engine

import (
	"context"
	"errors"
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
	RecoverDeclaredWorkload(context.Context, manifest.Identity, journal.Revision) (journal.Entry, error)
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
	// member is the enrollment of a member broker's launcher, nil for the
	// original or standalone broker.
	member uuid.UUID
}

// policy is the prepared policy of this launcher's broker.
func (l *boundLauncher) policy(ctx context.Context, store *journal.Journal) (journal.PolicyPublication, error) {
	if l.member == uuid.Nil {
		return store.PreparedPolicy(ctx, l.epoch)
	}
	prepared, err := store.MemberPolicy(ctx, l.member)
	if err == nil && prepared.Revision.Valid() && prepared.Revision.Epoch != l.epoch {
		return journal.PolicyPublication{}, journal.ErrPolicyEpoch
	}
	return prepared, err
}

// launcherFor is the launcher of the broker on member, an enrollment ID: the
// original broker's, which may be nil without a launch configuration, or the
// member broker's. A member without a broker holds with errMemberLaunch, one
// whose broker is not running yet with errMemberBroker.
func (q *workQueue) launcherFor(member string) (*boundLauncher, error) {
	if q.originalMember(member) {
		return q.launch, nil
	}
	broker := q.brokers.broker(member)
	if broker == nil {
		return nil, errMemberLaunch
	}
	if launch := broker.launcher(); launch != nil {
		return launch, nil
	}
	return nil, errMemberBroker
}

func (q *workQueue) reconcileBound(ctx context.Context, n node, rev journal.Revision) error {
	launch, launchErr := q.launcherFor(n.memberID())
	if errors.Is(launchErr, errMemberLaunch) {
		return launchErr
	}
	// Without a launcher the workload is still staged held: its grant
	// requires the staged instance.
	unlaunched := func() error {
		if launchErr != nil {
			return launchErr
		}
		return errBinding
	}
	stager, err := q.stagerOn(ctx, n.memberID())
	if err != nil {
		return err
	}
	entry, err := q.store.Get(ctx, n.key)
	if err != nil {
		return err
	}
	if launch == nil && entry.Applied != nil && !entry.Applied.Retained {
		return unlaunched()
	}
	missingBound := false
	if entry.Pending != nil {
		// Pending work belongs to the old grant. Journal recovery only
		// verifies its result, while a new grant still fences all writes.
		if _, err := stager.RecoverDeclaredWorkload(ctx, n.key, rev); err != nil {
			return err
		}
		entry, err = q.store.Get(ctx, n.key)
		if err != nil {
			return err
		}
	}
	if entry.Launch != nil && entry.Applied != nil && !entry.Applied.Retained && entry.Pending == nil && launch != nil {
		if err := q.recoverMissingBound(ctx, launch, n, rev, *entry.Applied, *entry.Launch); err != nil {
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
	if launch == nil {
		return unlaunched()
	}
	if err := q.stageGuard(ctx, n.key, rev); err != nil {
		return err
	}
	grant, publication, err := q.readyGrant(ctx, launch, n, rev)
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
		current, currentPublication, err := q.readyGrant(ctx, launch, n, active)
		if err != nil || currentPublication != publication || current.ID != grant.ID || current.ResourceID != grant.ResourceID {
			return errBinding
		}
		return nil
	}
	applier, err := q.launchApplier(ctx, launch, n.memberID(), guard)
	if err != nil {
		return err
	}
	n, err = q.withFiles(ctx, n, rev, stageInstance)
	if err != nil {
		return err
	}
	var refresh *reconcile.BoundRefresh
	if grant.RefreshInterval > 0 || len(n.certificates) > 0 || (n.binding != nil && len(n.binding.StaticTreeFiles)+len(n.binding.LiveTreeRoots) > 0) {
		refresh = &reconcile.BoundRefresh{}
		if n.binding != nil {
			// Live roots are passed even without static siblings left, so
			// that removing the last one is still compared.
			refresh.StaticTreeFiles, refresh.LiveTreeRoots = n.binding.StaticTreeFiles, n.binding.LiveTreeRoots
		}
		if grant.RefreshInterval > 0 || len(n.certificates) > 0 {
			manager := secretRefreshControl{rpc: launch.rpc, store: q.store, source: rev, binding: grant.ID, revision: publication, liveOnly: liveOnly(grant)}
			refresh.BeforeStart = manager.prepare
			if grant.RefreshInterval > 0 {
				refresh.Changed, refresh.Consume = manager.changed, manager.consume
				refresh.ValidateLive, refresh.LiveApplied = manager.liveCurrent, manager.liveApplied
			}
		}
	}
	return applier.WithLiveFiles(n.liveFileDevices()).BoundInstance(ctx, *n.instance, rev, launch.volumes, grant, publication, refresh)
}

// readyGrant is the native dispatch fence of a bound start: the grant of n in
// the prepared policy of launch's broker, acknowledged by that broker for its
// current session and, when the reconciler delivers material, holding the
// issued generation. One member's broker never stands in for another's.
func (q *workQueue) readyGrant(ctx context.Context, launch *boundLauncher, n node, rev journal.Revision) (policy.Binding, policy.Revision, error) {
	prepared, err := launch.policy(ctx, q.store)
	if err != nil || prepared.Source != rev {
		return policy.Binding{}, policy.Revision{}, errBinding
	}
	snapshot, err := policy.DecodeBundle(prepared.Data)
	if err != nil || snapshot.Revision != prepared.Revision {
		return policy.Binding{}, policy.Revision{}, errBinding
	}
	ack, err := readBrokerAck(ctx, launch.rpc, prepared.Revision)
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
			if launch.material != nil {
				if err := launch.material.confirm(ctx, launch.rpc, prepared.Revision, binding); err != nil {
					return policy.Binding{}, policy.Revision{}, err
				}
			}
			return binding, prepared.Revision, nil
		}
	}
	return policy.Binding{}, policy.Revision{}, errBinding
}

func (q *workQueue) revokeBound(ctx context.Context, key manifest.Identity, rev journal.Revision, stopUnlaunched bool) (bool, error) {
	if (q.launch == nil && q.brokers == nil) || key.Kind != manifest.InstanceKind || manifest.ManagementName(key.Name) {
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
	// Only the broker of the instance's own member can acknowledge the
	// revocation.
	member := q.recordMember(ctx, entry)
	launch, err := q.launcherFor(member)
	if err != nil {
		return true, err
	}
	if launch == nil {
		return false, nil
	}
	guard := func(ctx context.Context, requested manifest.Identity, active journal.Revision) error {
		if requested != key || active != rev || !q.apply {
			return reconcile.ErrGuard
		}
		source, err := readSource(ctx, q.st)
		if err != nil || !source.mayRetire(key) || source.Revision != active {
			return reconcile.ErrGuard
		}
		if target, known := q.observationOf(ctx, source.graph, key); !known || !q.covered(ctx, target.Scope) {
			return reconcile.ErrGuard
		}
		if n, desired := source.graph.nodes[nativeID(key)]; desired && n.binding != nil {
			return reconcile.ErrGuard
		}
		prepared, err := launch.policy(ctx, q.store)
		if err != nil || prepared.Source != active {
			return errBinding
		}
		snapshot, err := policy.DecodeBundle(prepared.Data)
		if err != nil || snapshot.Revision != prepared.Revision {
			return errBinding
		}
		ack, err := readBrokerAck(ctx, launch.rpc, prepared.Revision)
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
	applier, err := q.launchApplier(ctx, launch, member, guard)
	if err != nil {
		return true, err
	}
	return true, applier.RevokeBound(ctx, key, rev)
}

// launchApplier is the launcher's applier for one member's instance, bound
// to that member in cluster mode.
func (q *workQueue) launchApplier(ctx context.Context, launch *boundLauncher, member string, guard reconcile.Guard) (*reconcile.Applier, error) {
	if q.members != nil {
		applier, err := reconcile.NewForMembers(q.store, guard, launch.options)
		if err != nil {
			return nil, err
		}
		return q.on(ctx, applier, member)
	}
	return reconcile.New(launch.native, q.store, guard, launch.options)
}

// recoverMissingBound detects a Doppler-bound instance that was deleted
// out-of-band in Incus. It repairs proven name drift before considering
// removal of the old association and checks broker revocation before reset.
func (q *workQueue) recoverMissingBound(ctx context.Context, launcher *boundLauncher, n node, rev journal.Revision, applied journal.Applied, launch journal.Launch) error {
	var missing bool
	var err error
	native := launcher.native
	if q.members != nil {
		// Read through the instance's own member, as every node's work does.
		if native, err = q.writerOn(ctx, n.memberID()); err != nil {
			return err
		}
	}
	if launcher.instanceMissing != nil {
		missing, err = launcher.instanceMissing(ctx, n.key.Name)
	} else if native != nil {
		_, _, getErr := native.GetInstance(ctx, n.key.Name)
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
	if native != nil {
		stager, err := q.launchApplier(ctx, launcher, n.memberID(), q.stageGuard)
		if err != nil {
			return err
		}
		if err := stager.RestoreInstanceName(ctx, n.key, rev); err == nil {
			return nil
		} else if !errors.Is(err, journal.ErrOwnership) {
			return err
		}
	}
	prepared, err := launcher.policy(ctx, q.store)
	if err != nil || prepared.Source != rev {
		return errBinding
	}
	ack, err := readBrokerAck(ctx, launcher.rpc, prepared.Revision)
	if err != nil {
		return errBinding
	}
	if native != nil && !native.ProveProjectInstanceIdentityAbsent(ctx, n.key.Name, applied.NativeUUID, applied.Marker.Resource.String()) {
		return journal.ErrOwnership
	}
	if err := q.store.ResetMissingBoundInstance(ctx, n.key, rev, applied, launch, ack, brokerAckMaxAge); err != nil {
		if err == journal.ErrPending {
			return errBinding
		}
		return err
	}
	return nil
}

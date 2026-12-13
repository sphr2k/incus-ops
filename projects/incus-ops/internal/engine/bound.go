package engine

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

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
	native  *incusapi.Writer
	volumes *reconcile.LaunchVolumes
	rpc     *brokercontrol.Client
	epoch   uuid.UUID
	options reconcile.Options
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
	if entry.Applied != nil && launch != nil {
		reset, err := q.recoverMissingBound(ctx, launch, n, rev, entry)
		if err != nil {
			return err
		}
		if reset {
			entry, err = q.store.Get(ctx, n.key)
			if err != nil {
				return err
			}
		}
	}
	if entry.Pending != nil {
		// Pending work on a live instance belongs to the old grant. Journal
		// recovery verifies its result before the next grant fences writes.
		entry, err = stager.RecoverDeclaredWorkload(ctx, n.key, rev)
		if err != nil {
			return err
		}
	}
	if entry.Launch == nil || (entry.Applied != nil && entry.Applied.Retained) {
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
	readGrant := q.readyGrant
	if n.instance.Spec.PowerState == "Stopped" {
		// Stopping requires current policy, independently of provider availability.
		readGrant = q.acknowledgedGrant
	}
	grant, publication, err := readGrant(ctx, launch, n, rev)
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
		current, currentPublication, err := readGrant(ctx, launch, n, active)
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
			manager := secretRefreshControl{node: n, native: launch.native, rpc: launch.rpc, store: q.store, source: rev, binding: grant.ID, revision: publication, liveOnly: liveOnly(grant)}
			refresh.BeforeStart = manager.prepare
			if grant.RefreshInterval > 0 {
				refresh.Changed, refresh.Consume = manager.changed, manager.consume
				refresh.RecoverStartup = manager.recoverStartup
				refresh.ValidateLive, refresh.LiveApplied = manager.liveCurrent, manager.liveApplied
			}
		}
	}
	if refresh == nil {
		refresh = &reconcile.BoundRefresh{}
	}
	refresh.AuthorizeStart = func(ctx context.Context) error {
		if n.instance.APIVersion == manifest.LifecycleVersion && launch.material == nil {
			return errBinding
		}
		return guard(ctx, n.key, rev)
	}
	refresh.DaemonStart = q.boundDaemonStart(ctx, launch.native, n, rev, grant.ResourceID)
	return applier.WithLiveFiles(n.liveFileDevices()).BoundInstance(ctx, *n.instance, rev, launch.volumes, grant, publication, refresh)
}

// readyGrant fences dispatch on a current grant and, when the reconciler
// delivers material, a fresh generation resident on this member's broker.
func (q *workQueue) readyGrant(ctx context.Context, launch *boundLauncher, n node, rev journal.Revision) (policy.Binding, policy.Revision, error) {
	binding, publication, err := q.acknowledgedGrant(ctx, launch, n, rev)
	if err != nil {
		return policy.Binding{}, policy.Revision{}, err
	}
	if launch.material != nil {
		if err := launch.material.confirm(ctx, launch.rpc, publication, binding); err != nil {
			return policy.Binding{}, policy.Revision{}, err
		}
	}
	return binding, publication, nil
}

func (q *workQueue) acknowledgedGrant(ctx context.Context, launch *boundLauncher, n node, rev journal.Revision) (policy.Binding, policy.Revision, error) {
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

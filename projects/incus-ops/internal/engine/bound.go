package engine

import (
	"context"
	"maps"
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
	Recover(context.Context, manifest.Identity, journal.Revision) (journal.Entry, error)
}

type boundLauncher struct {
	native  *incusapi.Writer
	volumes *reconcile.LaunchVolumes
	rpc     *brokercontrol.Client
	epoch   uuid.UUID
	options reconcile.Options
}

func (q *workQueue) reconcileBound(ctx context.Context, n node, rev journal.Revision) error {
	entry, err := q.store.Get(ctx, n.key)
	if err != nil {
		return err
	}
	if q.launch == nil && entry.Applied != nil && !entry.Applied.Retained {
		return errBinding
	}
	if entry.Launch == nil || entry.Applied != nil && entry.Applied.Retained {
		if err := q.stager.StageInstance(ctx, *n.instance, rev); err != nil {
			return err
		}
	} else if entry.Pending != nil {
		// Pending work belongs to the old grant. Journal recovery only
		// verifies its result, while a new grant still fences all writes.
		if _, err := q.stager.Recover(ctx, n.key, rev); err != nil {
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
	applier, err := reconcile.New(q.launch.native, q.store, guard, q.launch.options)
	if err != nil {
		return err
	}
	n, err = q.withFiles(ctx, n, rev, stageInstance)
	if err != nil {
		return err
	}
	var refresh *reconcile.BoundRefresh
	if grant.RefreshInterval > 0 {
		manager := secretRefreshControl{rpc: q.launch.rpc, store: q.store, source: rev, binding: grant.ID, revision: publication}
		refresh = &reconcile.BoundRefresh{BeforeStart: manager.prepare}
		if n.instance.Spec.SecretRefresh != nil && n.instance.Spec.SecretRefresh.RestartOnChange {
			refresh.ConsumeRestart = manager.consume
		}
	}
	return applier.BoundInstance(ctx, *n.instance, rev, q.launch.volumes, grant, publication, refresh)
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
	mapping := make(map[string]string, len(n.binding.Spec.Env))
	for _, key := range n.binding.Spec.Env {
		mapping[key.Name] = key.Key
	}
	files := make(map[string]string, len(n.binding.Spec.Files))
	for _, ref := range n.binding.Spec.Files {
		files[ref.Path] = ref.Key
	}
	for _, binding := range snapshot.Bundle.Bindings {
		if binding.Project == n.key.Project && binding.Instance == n.key.Name && binding.Provider == n.binding.Spec.Provider &&
			maps.Equal(mapping, binding.Env) && maps.Equal(files, binding.Files) && sameOutputSelectors(binding.Outputs, n.binding.Spec.Outputs) &&
			ack.Confirm(prepared.Revision, binding.ID, time.Now(), brokerAckMaxAge) == nil {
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
	guard := func(ctx context.Context, requested manifest.Identity, active journal.Revision) error {
		if requested != key || active != rev || !q.apply || !q.covered(ctx, observation(key).Scope) {
			return reconcile.ErrGuard
		}
		source, err := readSource(ctx, q.st)
		if err != nil || !source.Fresh || source.Revision != active || source.graph == nil {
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
	applier, err := reconcile.New(q.launch.native, q.store, guard, q.launch.options)
	if err != nil {
		return true, err
	}
	return true, applier.RevokeBound(ctx, key, rev)
}

package reconcile

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func (a *Applier) applyDeletionPolicy(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if err != nil {
		return err
	}
	if entry.Applied == nil {
		return journal.ErrOwnership
	}
	// Legacy observations without a native identity cannot establish policy.
	if live.volume != nil && entry.Applied.VolumeCreatedAt == "" ||
		live.instance != nil && entry.Applied.NativeUUID == "" {
		return nil
	}
	return a.journal.ApplyDeletionPolicy(ctx, key, rev, live.live())
}

// Prune deletes an absent Git declaration only after recording the intent and
// confirming its previously accepted native incarnation. Retained identifies
// separately managed custom volumes. Cluster writes require the separately
// scoped writer and its approved member pools.
func (a *Applier) Prune(ctx context.Context, target journal.PruneTarget, rev journal.Revision,
	retained map[manifest.Identity]bool, revoke func() error, memberPools ...string,
) error {
	if !a.options.AllowPower {
		return ErrGuard
	}
	check := func(ctx context.Context, live resourceState, entry journal.Entry) error {
		return a.checkPrune(ctx, live, entry, target, retained, memberPools)
	}
	scoped := *a
	scoped.pruneCheck = check
	a = &scoped
	key := target.Key
	accepted, allowed, err := a.journal.PruneTarget(ctx, rev, key)
	if err != nil {
		return err
	}
	if !allowed || accepted != target {
		return ErrGuard
	}
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if err != nil {
		return err
	}
	if !WorkloadQuiescent(ctx, a.native, nil) {
		return ErrRecovery
	}
	if err := check(ctx, live, entry); err != nil {
		return err
	}
	// Running workloads carry the derived boot.autostart=true. Disable native
	// boot first so a daemon start cannot revive the instance being removed.
	if !nativeBootDisabled(live.instance) {
		if err := a.disableNativeBoot(ctx, key, rev, entry, live); err != nil {
			return err
		}
		if entry, live, err = a.entryAndRead(ctx, key, rev); err != nil {
			return err
		}
		if err := check(ctx, live, entry); err != nil {
			return err
		}
		if !nativeBootDisabled(live.instance) {
			return ErrUnsupported
		}
	}
	if err := a.guard(ctx, key, rev); err != nil {
		return err
	}
	if err := revoke(); err != nil {
		return err
	}
	entry, live, err = a.entryAndRead(ctx, key, rev)
	if err != nil {
		return err
	}
	if err := check(ctx, live, entry); err != nil {
		return err
	}
	if !nativeBootDisabled(live.instance) {
		return ErrUnsupported
	}
	if live.instance.StatusCode == api.Running {
		if err := a.power(ctx, key, rev, "Stopped", func(current resourceState) bool {
			return current.nativeUUID() == target.NativeUUID && current.marker.Resource == target.Resource
		}); err != nil {
			return err
		}
		entry, live, err = a.entryAndRead(ctx, key, rev)
		if err != nil {
			return err
		}
	}
	request := journal.Request{Key: key, Revision: rev, Live: live.live(), Action: journal.Delete,
		Lifecycle: journal.Disposable, DesiredHash: entry.Applied.Marker.Desired,
		Postcondition: journal.Hash([]byte("absent")), RootSource: entry.Applied.RootSource}
	return a.execute(ctx, plan{
		request: request,
		check: func(current resourceState) bool {
			return current.instance != nil && current.instance.StatusCode == api.Stopped
		},
		submit: func(ctx context.Context, _ journal.Intent) (uuid.UUID, error) {
			current, err := a.read(ctx, key)
			if err != nil || current.instance == nil || current.live() != live.live() || current.instance.StatusCode != api.Stopped {
				return uuid.Nil, incusapi.ErrNotDispatched
			}
			if err := check(ctx, current, entry); err != nil {
				return uuid.Nil, errors.Join(incusapi.ErrNotDispatched, err)
			}
			if !nativeBootDisabled(current.instance) {
				return uuid.Nil, incusapi.ErrNotDispatched
			}
			if !WorkloadQuiescent(ctx, a.native, nil) {
				return uuid.Nil, incusapi.ErrNotDispatched
			}
			if err := a.guard(ctx, key, rev); err != nil {
				return uuid.Nil, errors.Join(incusapi.ErrNotDispatched, err)
			}
			final, err := a.read(ctx, key)
			if err != nil || final.instance == nil || final.live() != current.live() || final.instance.StatusCode != api.Stopped ||
				!maps.Equal(final.instance.ExpandedConfig, current.instance.ExpandedConfig) ||
				!maps.EqualFunc(final.instance.ExpandedDevices, current.instance.ExpandedDevices, maps.Equal) {
				return uuid.Nil, incusapi.ErrNotDispatched
			}
			return a.native.DeleteWorkload(ctx, key.Name, target.NativeUUID, final.etag, a.member.ID)
		},
	})
}

func (a *Applier) checkPruneIdentity(ctx context.Context, live resourceState, entry journal.Entry, target journal.PruneTarget) error {
	if live.instance == nil || entry.Applied == nil || live.nativeUUID() != target.NativeUUID ||
		live.marker.Resource != target.Resource || entry.Applied.Member != a.memberID() || live.marker != entry.Applied.Marker ||
		(a.member.ID != uuid.Nil && live.instance.Location != a.member.Name) {
		return journal.ErrOwnership
	}
	if err := a.native.CheckPruneMember(ctx, a.member.ID); err != nil {
		return errors.Join(ErrRead, err)
	}
	items, err := a.native.ListIdentityInstances(ctx)
	if err != nil {
		return errors.Join(ErrRead, err)
	}
	name, err := matchInstance(items, *entry.Applied)
	if err != nil || name != live.instance.Name {
		return journal.ErrOwnership
	}
	if a.member.ID != uuid.Nil && !slices.ContainsFunc(items, func(item api.Instance) bool {
		return item.Name == name && item.Location == a.member.Name
	}) {
		return journal.ErrOwnership
	}
	return nil
}

func (a *Applier) checkPrune(ctx context.Context, live resourceState, entry journal.Entry, target journal.PruneTarget,
	retained map[manifest.Identity]bool, memberPools []string,
) error {
	instance := live.instance
	if !OwnedOCIInstance(instance) || instance.Stateful ||
		util.IsTrue(instance.ExpandedConfig["security.protection.delete"]) {
		return ErrUnsupported
	}
	if err := a.checkPruneIdentity(ctx, live, entry, target); err != nil {
		return err
	}
	if a.member.ID != uuid.Nil && a.native.CheckVolumeProject(ctx) != nil {
		return ErrUnsupported
	}
	if err := a.native.CheckPruneInventory(ctx, instance.Name); err != nil {
		return ErrUnsupported
	}
	root := false
	for name, device := range instance.ExpandedDevices {
		switch device["type"] {
		case "nic", "none":
			continue
		case "disk":
		default:
			return ErrUnsupported
		}
		poolAllowed := a.member.ID == uuid.Nil || slices.Contains(memberPools, device["pool"])
		if device["path"] == "/" && device["pool"] != "" && device["source"] == "" && !root {
			if !poolAllowed {
				return ErrUnsupported
			}
			if a.member.ID != uuid.Nil {
				pool, _, err := a.native.GetPool(ctx, device["pool"])
				if err != nil || !incusapi.PoolManaged(pool, device["pool"]) || pool.Driver != "dir" ||
					!slices.Contains(pool.Locations, a.member.Name) {
					return ErrUnsupported
				}
			}
			root = true
			continue
		}
		if !slices.Contains(entry.Applied.OwnedFields, ownership.Field{Kind: ownership.Device, Name: name}) ||
			!maps.Equal(instance.Devices[name], device) {
			return ErrUnsupported
		}
		if poolAllowed && strings.HasPrefix(name, "ops-file-") && device["readonly"] == "true" &&
			a.native.CheckFileProjection(ctx, device["pool"], device["source"], live.marker.Controller) {
			continue
		}
		if entry.Launch != nil && device["readonly"] == "true" &&
			(name == "ops-init" || name == "ops-launch" || name == "ops-socket" || name == secretFilesDevice) {
			continue
		}
		volume := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: entry.Key.Project,
			Pool: device["pool"], Name: device["source"], Member: a.memberID()}
		if !poolAllowed || !retained[volume] {
			return ErrUnsupported
		}
		actual, _, err := a.native.GetCustomVolume(ctx, volume.Pool, volume.Name)
		if err != nil || actual == nil || actual.Name != volume.Name || actual.Type != "custom" ||
			actual.ContentType != "filesystem" || (actual.Project != "" && actual.Project != volume.Project) {
			return ErrUnsupported
		}
	}
	if !root {
		return ErrUnsupported
	}
	return nil
}

func (a *Applier) recoverPruned(ctx context.Context, entry journal.Entry) error {
	pending := entry.Pending
	unknown := pending.Operation == uuid.Nil
	failed := false
	if pending.Operation != uuid.Nil {
		op, err := a.native.Operation(ctx, pending.Operation)
		switch {
		case op == nil && api.StatusErrorCheck(err, http.StatusNotFound):
			unknown = true
			if !a.native.NoActiveProjectOperations(ctx) {
				return pendingRecovery(pending, "native_operation_unavailable", ErrRecovery)
			}
		case err == nil && op != nil && op.ID == pending.Operation.String() && incusapi.TerminalOperationStatus(op.StatusCode):
			failed = op.StatusCode != api.Success
		default:
			return pendingRecovery(pending, "native_operation_unavailable", ErrRecovery)
		}
	} else if !a.native.NoActiveProjectOperations(ctx) {
		return pendingRecovery(pending, "native_operation_unavailable", ErrRecovery)
	}
	live, err := a.read(ctx, entry.Key)
	if failed && err == nil && live.present() && live.marker == pending.Marker && live.nativeUUID() == pending.NativeUUID &&
		live.live().Fingerprint == pending.Before {
		if err := a.journal.ConfirmRejected(ctx, entry.Key, pending.ID, pending.Operation, pending.Before); err == nil {
			return ErrOperation
		}
	}
	// The response may have been lost before Incus admitted the request.
	// An idle project and the same stopped original allow a fresh decision
	// under current Git, never a replay of the old name-based request.
	if unknown && err == nil && live.instance != nil && live.instance.StatusCode == api.Stopped &&
		live.marker == pending.Marker && live.nativeUUID() == pending.NativeUUID &&
		live.live().Fingerprint == pending.Before && pending.Member == a.memberID() {
		target := journal.PruneTarget{Key: entry.Key, NativeUUID: pending.NativeUUID, Resource: pending.Marker.Resource}
		if err := a.checkPruneIdentity(ctx, live, entry, target); err != nil {
			return err
		}
		if !WorkloadQuiescent(ctx, a.native, pending) {
			return pendingRecovery(pending, "native_operation_unavailable", ErrRecovery)
		}
		last, err := a.read(ctx, entry.Key)
		if err == nil && last.instance != nil && last.instance.StatusCode == api.Stopped && last.live() == live.live() {
			if err := a.journal.ReleaseUnappliedDelete(ctx, entry.Key, pending.ID, last.live()); err != nil {
				return err
			}
			return ErrOperation
		}
	}
	if err != nil || !a.prunedIdentityAbsent(ctx, entry.Key, live, pending) {
		return pendingRecovery(pending, "native_prune_not_confirmed", ErrRecovery)
	}
	return a.journal.CommitPruned(ctx, entry.Key, pending.ID)
}

// A replacement at the name can establish that the submitted delete's
// original target is gone, provided authoritative inventory excludes a rename.
func (a *Applier) prunedIdentityAbsent(ctx context.Context, key manifest.Identity, live resourceState, pending *journal.Intent) bool {
	if !live.present() {
		return a.native.ProveProjectInstanceIdentityAbsent(ctx, key.Name, pending.NativeUUID, pending.Marker.Resource.String())
	}
	if live.nativeUUID() == "" || live.nativeUUID() == pending.NativeUUID || live.marker.Resource == pending.Marker.Resource ||
		!WorkloadQuiescent(ctx, a.native, pending) {
		return false
	}
	items, err := a.native.ListIdentityInstances(ctx)
	if err != nil {
		return false
	}
	found := false
	for i := range items {
		item := resourceState{instance: &items[i]}
		if item.nativeUUID() == pending.NativeUUID ||
			item.instance.Config["user.incus-ops.resource-id"] == pending.Marker.Resource.String() {
			return false
		}
		if item.instance.Name == key.Name && item.nativeUUID() == live.nativeUUID() {
			found = true
		}
	}
	latest, err := a.read(ctx, key)
	return found && err == nil && latest.live() == live.live()
}

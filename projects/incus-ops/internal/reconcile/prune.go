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

// Prune deletes an absent Git declaration only after recording the intent and
// confirming its previously accepted native incarnation. Retained identifies
// separately managed custom volumes; none are deleted by this path.
func (a *Applier) Prune(ctx context.Context, target journal.PruneTarget, rev journal.Revision,
	retained map[manifest.Identity]bool, revoke func() error,
) error {
	if !a.options.AllowPower {
		return ErrGuard
	}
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
	// Running workloads carry the derived boot.autostart=true. Disable native
	// boot first so a daemon start cannot revive the instance being removed.
	if OwnedOCIInstance(live.instance) && entry.Applied != nil && !nativeBootDisabled(live.instance) &&
		live.nativeUUID() == target.NativeUUID && live.marker.Resource == target.Resource {
		if err := a.disableNativeBoot(ctx, key, rev, entry, live); err != nil {
			return err
		}
		if entry, live, err = a.entryAndRead(ctx, key, rev); err != nil {
			return err
		}
	}
	if err := a.checkPrune(ctx, live, entry, target, retained); err != nil {
		return err
	}
	if err := revoke(); err != nil {
		return err
	}
	entry, live, err = a.entryAndRead(ctx, key, rev)
	if err != nil {
		return err
	}
	if err := a.checkPrune(ctx, live, entry, target, retained); err != nil {
		return err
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
			if err := a.checkPrune(ctx, current, entry, target, retained); err != nil {
				return uuid.Nil, errors.Join(incusapi.ErrNotDispatched, err)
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
			return a.native.DeleteWorkload(ctx, key.Name)
		},
	})
}

func (a *Applier) checkPrune(ctx context.Context, live resourceState, entry journal.Entry, target journal.PruneTarget,
	retained map[manifest.Identity]bool,
) error {
	instance := live.instance
	if !OwnedOCIInstance(instance) || instance.Stateful || entry.Applied == nil ||
		live.nativeUUID() != target.NativeUUID || live.marker.Resource != target.Resource ||
		util.IsTrue(instance.ExpandedConfig["security.protection.delete"]) ||
		util.IsTrue(instance.ExpandedConfig["boot.autostart"]) {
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
		if device["path"] == "/" && device["pool"] != "" && device["source"] == "" && !root {
			root = true
			continue
		}
		if !slices.Contains(entry.Applied.OwnedFields, ownership.Field{Kind: ownership.Device, Name: name}) ||
			!maps.Equal(instance.Devices[name], device) {
			return ErrUnsupported
		}
		if strings.HasPrefix(name, "ops-file-") && device["readonly"] == "true" &&
			a.native.CheckPruneProjection(ctx, device["pool"], device["source"], live.marker.Controller) {
			continue
		}
		if entry.Launch != nil && device["readonly"] == "true" &&
			(name == "ops-init" || name == "ops-launch" || name == "ops-socket" || name == secretFilesDevice) {
			continue
		}
		volume := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: entry.Key.Project,
			Pool: device["pool"], Name: device["source"]}
		if !retained[volume] {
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
	failed := false
	if pending.Operation != uuid.Nil {
		op, err := a.native.Operation(ctx, pending.Operation)
		switch {
		case op == nil && api.StatusErrorCheck(err, http.StatusNotFound):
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
	if err != nil || live.present() {
		return pendingRecovery(pending, "native_prune_not_confirmed", ErrRecovery)
	}
	return a.journal.CommitPruned(ctx, entry.Key, pending.ID)
}

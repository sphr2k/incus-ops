package reconcile

import (
	"context"
	"errors"
	"maps"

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

// deletionPolicyKey records the deletion policy last applied to an object. It
// is written with the ownership marker and decides pruning (ADR-043).
const deletionPolicyKey = "user.incus-ops.deletion-policy"

// observedPolicy returns the deletion policy recorded on the observed object.
// It is empty when the object carries no key.
func observedPolicy(live resourceState) string {
	switch {
	case live.instance != nil:
		return live.instance.Config[deletionPolicyKey]
	case live.volume != nil:
		return live.volume.Config[deletionPolicyKey]
	}
	return ""
}

// deletable reports whether the observed incarnation carries the Delete policy
// last applied to it. A missing, unknown or unreadable value grants nothing,
// which includes legacy objects written before the key existed.
func deletable(entry journal.Entry, live resourceState) bool {
	return entry.Applied != nil && live.present() && observedPolicy(live) == "Delete"
}

// Deletable reports whether the observed instance or custom volume may be
// pruned once its declaration is absent. The caller still applies the global
// and removal gates.
func (a *Applier) Deletable(ctx context.Context, key manifest.Identity, rev journal.Revision) (bool, error) {
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if err != nil {
		return false, err
	}
	return deletable(entry, live), nil
}

// Prune deletes an absent declaration only after confirming the Delete policy
// and the native incarnation last applied to it. Retained identifies separately
// managed custom volumes; none are deleted by this path.
func (a *Applier) Prune(ctx context.Context, key manifest.Identity, rev journal.Revision,
	retained map[manifest.Identity]bool, revoke func() error,
) error {
	if !a.options.AllowPower {
		return ErrGuard
	}
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if err != nil {
		return err
	}
	if !deletable(entry, live) {
		return ErrUnsupported
	}
	// Running workloads carry the derived boot.autostart=true. Disable native
	// boot first so a daemon start cannot revive the instance being removed.
	if OwnedOCIInstance(live.instance) && !nativeBootDisabled(live.instance) {
		if err := a.disableNativeBoot(ctx, key, rev, entry, live); err != nil {
			return err
		}
		if entry, live, err = a.entryAndRead(ctx, key, rev); err != nil {
			return err
		}
	}
	if err := a.checkPrune(ctx, live, entry, retained); err != nil {
		return err
	}
	if err := revoke(); err != nil {
		return err
	}
	entry, live, err = a.entryAndRead(ctx, key, rev)
	if err != nil {
		return err
	}
	if err := a.checkPrune(ctx, live, entry, retained); err != nil {
		return err
	}
	if live.instance.StatusCode == api.Running {
		if err := a.power(ctx, key, rev, "Stopped", func(current resourceState) bool {
			return current.nativeUUID() == entry.Applied.NativeUUID && current.marker.Resource == entry.Applied.Marker.Resource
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
		submit: func(ctx context.Context, _ journal.Marker) (uuid.UUID, error) {
			current, err := a.read(ctx, key)
			if err != nil || current.instance == nil || current.live() != live.live() || current.instance.StatusCode != api.Stopped {
				return uuid.Nil, incusapi.ErrNotDispatched
			}
			if err := a.checkPrune(ctx, current, entry, retained); err != nil {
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

// PruneVolume deletes a custom volume whose observed incarnation carries the
// Delete policy last applied to it. Native users of the volume block the
// deletion until they are gone, so instances are removed first. The name-based
// DELETE is preceded by a fresh read of the marker and creation time.
func (a *Applier) PruneVolume(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	if !a.options.AllowPower {
		return ErrGuard
	}
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if err != nil {
		return err
	}
	if !deletable(entry, live) || !prunableVolume(live.volume) {
		return ErrUnsupported
	}
	if err := a.native.CheckVolumePruneInventory(ctx, key.Pool, key.Name); err != nil {
		return ErrUnsupported
	}
	request := journal.Request{Key: key, Revision: rev, Live: live.live(), Action: journal.Delete,
		Lifecycle: journal.Persistent, DesiredHash: entry.Applied.Marker.Desired,
		Postcondition: journal.Hash([]byte("absent"))}
	return a.execute(ctx, plan{
		request: request,
		submit: func(ctx context.Context, _ journal.Marker) (uuid.UUID, error) {
			current, err := a.read(ctx, key)
			if err != nil || current.volume == nil || current.live() != live.live() || !prunableVolume(current.volume) {
				return uuid.Nil, incusapi.ErrNotDispatched
			}
			if err := a.native.CheckVolumePruneInventory(ctx, key.Pool, key.Name); err != nil {
				return uuid.Nil, errors.Join(incusapi.ErrNotDispatched, err)
			}
			return a.native.DeleteVolume(ctx, key.Pool, key.Name)
		},
	})
}

// prunableVolume rejects volumes that Incus refuses to delete or that native
// users still reference. Protection stays with the operator.
func prunableVolume(volume *api.StorageVolume) bool {
	return volume != nil && volume.Type == "custom" && len(volume.UsedBy) == 0 &&
		!util.IsTrue(volume.Config["security.protection.delete"])
}

func (a *Applier) checkPrune(ctx context.Context, live resourceState, entry journal.Entry, retained map[manifest.Identity]bool) error {
	instance := live.instance
	if !OwnedOCIInstance(instance) || instance.Stateful || !deletable(entry, live) ||
		entry.Applied.NativeUUID == "" || entry.Applied.Lifecycle != journal.Disposable ||
		live.nativeUUID() != entry.Applied.NativeUUID || live.marker.Resource != entry.Applied.Marker.Resource ||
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
			a.native.CheckFileProjection(ctx, device["pool"], device["source"], live.marker.Controller) {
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

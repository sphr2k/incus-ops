package incusapi

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// CheckPruneInventory rejects the native dependencies that DELETE would cascade.
func (w *Writer) CheckPruneInventory(ctx context.Context, name string) error {
	client := w.server.WithContext(ctx)
	snapshots, err := client.GetInstanceSnapshotNames(name)
	if err != nil || len(snapshots) != 0 {
		return errors.Join(ErrUnsafeMutation, err)
	}
	backups, err := client.GetInstanceBackupNames(name)
	if err != nil || len(backups) != 0 {
		return errors.Join(ErrUnsafeMutation, err)
	}
	return nil
}

// DeleteWorkload sends the name-based DELETE after the reconciler's final
// same-project UUID check. Incus 7.7 requires a single-writer project.
func (w *Writer) DeleteWorkload(ctx context.Context, name string) (uuid.UUID, error) {
	if w.member != "" {
		return uuid.Nil, errors.Join(ErrNotDispatched, ErrClusterMember)
	}
	return operationID(w.server.WithContext(ctx).DeleteInstance(name))
}

// CheckVolumePruneInventory rejects snapshots that a custom volume DELETE would
// remove with it.
func (w *Writer) CheckVolumePruneInventory(ctx context.Context, pool, name string) error {
	snapshots, err := w.server.WithContext(ctx).GetStoragePoolVolumeSnapshotNames(pool, "custom", name)
	if err != nil || len(snapshots) != 0 {
		return errors.Join(ErrUnsafeMutation, err)
	}
	return nil
}

// DeleteVolume sends the name-based DELETE for a custom volume. The native
// call has no precondition, so the reconciler proves the incarnation at its
// last read before calling it.
func (w *Writer) DeleteVolume(ctx context.Context, pool, name string) (uuid.UUID, error) {
	if w.member != "" {
		return uuid.Nil, errors.Join(ErrNotDispatched, ErrClusterMember)
	}
	if err := w.CheckVolumeProject(ctx); err != nil {
		return uuid.Nil, errors.Join(ErrNotDispatched, err)
	}
	return uuid.Nil, w.server.WithContext(ctx).DeleteStoragePoolVolume(pool, "custom", name)
}

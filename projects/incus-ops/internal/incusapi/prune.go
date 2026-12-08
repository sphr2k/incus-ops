package incusapi

import (
	"context"
	"errors"
	"strings"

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

func (w *Writer) CheckPruneProjection(ctx context.Context, pool, source string, owner uuid.UUID) bool {
	name, found := strings.CutSuffix(source, fileProjectionContent)
	if !found || !strings.HasPrefix(name, "ops-file-") || strings.Contains(name, "/") {
		return false
	}
	volume, _, err := w.GetCustomVolume(ctx, pool, name)
	return err == nil && volume != nil && volume.Name == name && ownedProjection(*volume, owner)
}

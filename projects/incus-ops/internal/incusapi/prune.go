package incusapi

import (
	"context"
	"errors"
	"net/url"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

// CheckPruneInventory rejects the native dependencies that DELETE would cascade.
func (w *Writer) CheckPruneInventory(ctx context.Context, name string) error {
	if !w.server.HasExtension("container_backup") {
		return ErrUnsafeMutation
	}
	query := url.Values{"project": {w.project}}
	if w.member != "" {
		query.Set("target", w.member)
	}
	instance := "/1.0/instances/" + url.PathEscape(name)
	for _, suffix := range []string{"/snapshots", "/backups"} {
		items, err := queryInventory[string](ctx, w.server, instance+suffix, query)
		if err != nil || len(items) != 0 {
			return errors.Join(ErrUnsafeMutation, err)
		}
	}
	return nil
}

// CheckPruneMember ties a direct writer to its current enrolled address.
func (w *Writer) CheckPruneMember(ctx context.Context, enrollment uuid.UUID) error {
	if !w.clustered && w.member == "" && enrollment == uuid.Nil {
		return nil
	}
	if !w.shared || w.memberURL == "" {
		return ErrClusterMember
	}
	endpoint := &Client{server: w.inventoryServer(), clustered: w.clustered}
	member, err := endpoint.VerifyMemberEnrollment(ctx, w.member, enrollment)
	if err != nil || member.URL != w.memberURL {
		return errors.Join(ErrClusterMember, err)
	}
	return nil
}

// DeleteWorkload sends the name-based DELETE after the reconciler's final UUID
// check. Incus 7.7 forwards by database placement and has no conditional
// DELETE, so the single-writer project boundary must cover all members.
func (w *Writer) DeleteWorkload(ctx context.Context, name, nativeUUID, etag string, enrollment uuid.UUID) (uuid.UUID, error) {
	if err := w.CheckPruneMember(ctx, enrollment); err != nil {
		return uuid.Nil, errors.Join(ErrNotDispatched, err)
	}
	instance, currentETag, err := w.GetInstance(ctx, name)
	if err != nil || instance == nil {
		return uuid.Nil, errors.Join(ErrNotDispatched, err)
	}
	id, err := uuid.Parse(instance.Config["volatile.uuid"])
	if err != nil || id == uuid.Nil || id.String() != nativeUUID || !ExactETag(etag) ||
		currentETag != etag || instance.Name != name || (instance.Project != "" && instance.Project != w.project) ||
		instance.StatusCode != api.Stopped || instance.Stateful || instance.Ephemeral {
		return uuid.Nil, errors.Join(ErrNotDispatched, ErrUnsafeMutation)
	}
	return operationID(w.server.WithContext(ctx).DeleteInstance(name))
}

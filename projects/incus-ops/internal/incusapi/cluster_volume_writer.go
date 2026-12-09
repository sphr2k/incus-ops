package incusapi

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

// ClusterVolumeWriter exposes only explicitly targeted volume updates. Its
// caller must still prove ownership and serialize operations against moves.
type ClusterVolumeWriter struct{ client *Client }

func NewClusterVolumeWriter(client *Client) (*ClusterVolumeWriter, error) {
	if client == nil || !client.clustered || client.member != "" {
		return nil, ErrClusterMember
	}
	return &ClusterVolumeWriter{client: client}, nil
}

// Update checks enrollment and the configuration ETag before dispatch. Incus
// 7.7 does not include descriptions in volume ETags.
func (w *ClusterVolumeWriter) Update(ctx context.Context, member string, enrollment uuid.UUID, pool, name, etag string, put api.StorageVolumePut) error {
	if !ExactETag(etag) || put.Restore != "" {
		return errors.Join(ErrNotDispatched, ErrUnsafeMutation)
	}
	c := w.client
	if err := (&Writer{Client: c}).CheckVolumeProject(ctx); err != nil {
		return errors.Join(ErrNotDispatched, err)
	}
	if _, err := c.VerifyMemberEnrollment(ctx, member, enrollment); err != nil {
		return errors.Join(ErrNotDispatched, err)
	}
	target := c.server.WithContext(ctx).UseTarget(member)
	storage, _, err := target.UseProject(api.ProjectDefaultName).GetStoragePool(pool)
	if err != nil || storage == nil || storage.Name != pool || storage.Driver != "dir" || storage.Status != api.StoragePoolStatusCreated {
		return errors.Join(ErrNotDispatched, ErrClusterMember, err)
	}
	if err := verifyMemberUpdate(etag, func() (*api.StorageVolume, string, error) { return c.GetMemberCustomVolume(ctx, member, pool, name) }); err != nil {
		return err
	}
	if _, err := c.VerifyMemberEnrollment(ctx, member, enrollment); err != nil {
		return errors.Join(ErrNotDispatched, err)
	}
	return target.UpdateStoragePoolVolume(pool, "custom", name, put, etag)
}

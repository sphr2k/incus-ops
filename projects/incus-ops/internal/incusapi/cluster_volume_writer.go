package incusapi

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

// ClusterVolumeWriter exposes only explicitly targeted volume creates and updates. Its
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
	if err := w.checkTarget(ctx, member, enrollment, pool); err != nil {
		return err
	}
	if err := verifyMemberUpdate(etag, func() (*api.StorageVolume, string, error) { return c.GetMemberCustomVolume(ctx, member, pool, name) }); err != nil {
		return err
	}
	if _, err := c.VerifyMemberEnrollment(ctx, member, enrollment); err != nil {
		return errors.Join(ErrNotDispatched, err)
	}
	return c.server.WithContext(ctx).UseTarget(member).UpdateStoragePoolVolume(pool, "custom", name, put, etag)
}

// Create requires fresh member-scoped inventory before dispatch. A volume
// with the same name on another member does not block the create.
func (w *ClusterVolumeWriter) Create(ctx context.Context, member string, enrollment uuid.UUID, pool string, post api.StorageVolumesPost) error {
	if post.Name == "" || post.Type != "custom" || post.Restore != "" || (post.Source.Type != "" && post.Source.Type != "none") {
		return errors.Join(ErrNotDispatched, ErrUnsafeMutation)
	}
	if err := w.checkTarget(ctx, member, enrollment, pool); err != nil {
		return err
	}
	volumes, err := w.client.ListEnrolledMemberCustomVolumes(ctx, member, enrollment, pool)
	if err != nil {
		return errors.Join(ErrNotDispatched, err)
	}
	for _, volume := range volumes {
		if volume.Name == post.Name {
			return errors.Join(ErrNotDispatched, ErrUnsafeMutation)
		}
	}
	return w.client.server.WithContext(ctx).UseTarget(member).CreateStoragePoolVolume(pool, post)
}

func (w *ClusterVolumeWriter) checkTarget(ctx context.Context, member string, enrollment uuid.UUID, pool string) error {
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
	return nil
}

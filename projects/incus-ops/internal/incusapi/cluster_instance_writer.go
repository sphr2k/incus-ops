package incusapi

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

// ClusterInstanceWriter dispatches explicitly placed instance operations.
// Its caller owns the journal fence and must verify storage dependencies.
type ClusterInstanceWriter struct{ client *Client }

func NewClusterInstanceWriter(client *Client) (*ClusterInstanceWriter, error) {
	if client == nil || !client.clustered || client.member != "" {
		return nil, ErrClusterMember
	}
	return &ClusterInstanceWriter{client: client}, nil
}

// Create only accepts a project-local image fingerprint and an explicit
// architecture. It never lets the scheduler pick a different member.
func (w *ClusterInstanceWriter) Create(ctx context.Context, member string, enrollment uuid.UUID, post api.InstancesPost) (uuid.UUID, error) {
	rejected := func(err error) (uuid.UUID, error) { return uuid.Nil, errors.Join(ErrNotDispatched, err) }
	if !validMember.MatchString(post.Name) || post.Architecture == "" || post.Start || post.Ephemeral || post.Stateful || post.Restore != "" || (post.Type != api.InstanceTypeContainer && post.Type != api.InstanceTypeVM) || post.Source.Type != "image" || !ociFingerprint.MatchString(post.Source.Fingerprint) {
		return rejected(ErrUnsafeMutation)
	}
	c := w.client
	local, err := (&Writer{Client: c}).ProjectImages(ctx)
	if err != nil || !local {
		return rejected(errors.Join(ErrOCIImage, err))
	}
	image, _, err := c.server.WithContext(ctx).GetImage(post.Source.Fingerprint)
	if err != nil || image == nil || image.Fingerprint != post.Source.Fingerprint || image.Architecture != post.Architecture || image.Type != string(post.Type) {
		return rejected(errors.Join(ErrOCIImage, err))
	}
	instances, err := c.ListInstances(ctx)
	if err != nil {
		return rejected(err)
	}
	for _, instance := range instances {
		if instance.Name == post.Name {
			return rejected(ErrUnsafeMutation)
		}
	}
	actual, err := c.VerifyMemberEnrollment(ctx, member, enrollment)
	if err != nil {
		return rejected(err)
	}
	if actual.Architecture != post.Architecture {
		return rejected(ErrClusterMember)
	}
	// Rebuild the source so a caller cannot introduce a remote image fetch.
	post.Source = api.InstanceSource{Type: "image", Fingerprint: post.Source.Fingerprint}
	return operationID(c.server.WithContext(ctx).UseTarget(member).CreateInstance(post))
}

// Update requires current location, enrollment and ETag evidence. The caller
// must fence moves and verify ownership before planning the payload.
func (w *ClusterInstanceWriter) Update(ctx context.Context, member string, enrollment uuid.UUID, name, etag string, put api.InstancePut) (uuid.UUID, error) {
	if !ExactETag(etag) || put.Stateful || put.Restore != "" {
		return uuid.Nil, errors.Join(ErrNotDispatched, ErrUnsafeMutation)
	}
	c := w.client
	if err := verifyMemberUpdate(etag, func() (*api.Instance, string, error) {
		return c.GetEnrolledMemberInstance(ctx, member, enrollment, name)
	}); err != nil {
		return uuid.Nil, err
	}
	op, err := c.server.WithContext(ctx).UseTarget(member).UpdateInstance(name, put, etag)
	if op == nil && instanceUpdateDenied(err) {
		return uuid.Nil, errors.Join(ErrUnsafeMutation, err)
	}
	return operationID(op, err)
}

// ChangePower rechecks the native incarnation immediately before dispatch.
// Incus 7.7 does not enforce If-Match here; the caller must fence moves,
// serialize operations, and verify ownership and any broker readiness.
func (w *ClusterInstanceWriter) ChangePower(ctx context.Context, member string, enrollment uuid.UUID, name string, incarnation uuid.UUID, action string) (uuid.UUID, error) {
	if incarnation == uuid.Nil || (action != "start" && action != "stop") {
		return uuid.Nil, errors.Join(ErrNotDispatched, ErrUnsafeMutation)
	}
	c := w.client
	instance, _, err := c.GetEnrolledMemberInstance(ctx, member, enrollment, name)
	if err != nil {
		return uuid.Nil, errors.Join(ErrNotDispatched, err)
	}
	actual, err := uuid.Parse(instance.Config["volatile.uuid"])
	if err != nil || actual != incarnation {
		return uuid.Nil, errors.Join(ErrNotDispatched, ErrUnsafeMutation)
	}
	return operationID(c.server.WithContext(ctx).UseTarget(member).UpdateInstanceState(name, api.InstanceStatePut{Action: action, Timeout: 30}, ""))
}

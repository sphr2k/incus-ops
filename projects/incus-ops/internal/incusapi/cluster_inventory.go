package incusapi

import (
	"context"
	"net/url"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

// ListMemberCustomVolumes reads only one explicitly addressed member. A
// response containing an unknown or foreign location is not coverage evidence.
// Callers must separately verify member enrollment and reachability.
func (c *Client) ListMemberCustomVolumes(ctx context.Context, member, pool string) ([]api.StorageVolume, error) {
	if !c.clustered || c.member != "" || !validMember.MatchString(member) || pool == "" || !c.server.HasExtension("storage") {
		return nil, ErrClusterMember
	}
	query := url.Values{"project": {c.project}, "recursion": {"1"}, "target": {member}}
	items, err := queryInventory[api.StorageVolume](ctx, c.server, "/1.0/storage-pools/"+url.PathEscape(pool)+"/volumes/custom", query)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if item.Location != member || item.Name == "" || item.Type != "custom" || seen[item.Name] {
			return nil, ErrClusterMember
		}
		seen[item.Name] = true
	}
	return items, nil
}

// GetMemberCustomVolume reads the exact member-local volume and its ETag.
// A not-found response does not by itself establish complete member coverage.
func (c *Client) GetMemberCustomVolume(ctx context.Context, member, pool, name string) (*api.StorageVolume, string, error) {
	if !c.clustered || c.member != "" || !validMember.MatchString(member) || pool == "" || name == "" {
		return nil, "", ErrClusterMember
	}
	volume, etag, err := c.server.WithContext(ctx).UseTarget(member).GetStoragePoolVolume(pool, "custom", name)
	if err != nil {
		return nil, "", err
	}
	if volume == nil || volume.Location != member || volume.Name != name || volume.Type != "custom" {
		return nil, "", ErrClusterMember
	}
	return volume, etag, nil
}

// GetInstanceOnMember looks up the project-wide name, then verifies its actual
// placement. A moved instance is a conflict, not a missing instance.
func (c *Client) GetInstanceOnMember(ctx context.Context, member, name string) (*api.Instance, string, error) {
	if !c.clustered || c.member != "" || !validMember.MatchString(member) || name == "" {
		return nil, "", ErrClusterMember
	}
	instance, etag, err := c.GetInstance(ctx, name)
	if err != nil {
		return nil, "", err
	}
	if instance == nil || instance.Name != name || instance.Location != member {
		return nil, "", ErrClusterMember
	}
	return instance, etag, nil
}

// VerifyMemberEnrollment checks the operator-provisioned incarnation marker
// and availability before a caller trusts member-local observations.
func (c *Client) VerifyMemberEnrollment(ctx context.Context, name string, enrollment uuid.UUID) (*api.ClusterMember, error) {
	if !c.clustered || c.member != "" || !validMember.MatchString(name) || enrollment == uuid.Nil {
		return nil, ErrClusterMember
	}
	member, _, err := c.server.WithContext(ctx).GetClusterMember(name)
	if err != nil {
		return nil, err
	}
	if member == nil || member.ServerName != name || member.Status != "Online" || member.Config[enrollmentKey] != enrollment.String() {
		return nil, ErrClusterMember
	}
	return member, nil
}

// MemberEnrollment returns the enrollment marker of a cluster member, read
// through this client whether or not it is scoped to a member. An unmarked
// member returns "".
func (c *Client) MemberEnrollment(ctx context.Context, name string) (string, error) {
	if !c.clustered || !validMember.MatchString(name) {
		return "", ErrClusterMember
	}
	member, _, err := c.server.WithContext(ctx).GetClusterMember(name)
	if err != nil {
		return "", err
	}
	if member == nil || member.ServerName != name {
		return "", ErrClusterMember
	}
	return member.Config[enrollmentKey], nil
}

// ListEnrolledMemberCustomVolumes checks the enrollment on both sides of the
// inventory read. Even an empty response is discarded if membership changes
// during the read. This is observation evidence, not a mutation fence.
func (c *Client) ListEnrolledMemberCustomVolumes(ctx context.Context, member string, enrollment uuid.UUID, pool string) ([]api.StorageVolume, error) {
	if _, err := c.VerifyMemberEnrollment(ctx, member, enrollment); err != nil {
		return nil, err
	}
	volumes, err := c.ListMemberCustomVolumes(ctx, member, pool)
	if err != nil {
		return nil, err
	}
	if _, err := c.VerifyMemberEnrollment(ctx, member, enrollment); err != nil {
		return nil, err
	}
	return volumes, nil
}

// GetEnrolledMemberInstance brackets a project-wide instance lookup with
// enrollment checks. This is observation evidence, not an atomic write fence.
func (c *Client) GetEnrolledMemberInstance(ctx context.Context, member string, enrollment uuid.UUID, name string) (*api.Instance, string, error) {
	if _, err := c.VerifyMemberEnrollment(ctx, member, enrollment); err != nil {
		return nil, "", err
	}
	instance, etag, lookupErr := c.GetInstanceOnMember(ctx, member, name)
	if _, err := c.VerifyMemberEnrollment(ctx, member, enrollment); err != nil {
		return nil, "", err
	}
	return instance, etag, lookupErr
}

// OperationOnMember returns an operation only if Incus attributes it to the
// original enrolled member. Missing records are not proof of no mutation.
func (c *Client) OperationOnMember(ctx context.Context, member string, enrollment, id uuid.UUID) (*api.Operation, error) {
	if id == uuid.Nil {
		return nil, ErrUnsafeMutation
	}
	if _, err := c.VerifyMemberEnrollment(ctx, member, enrollment); err != nil {
		return nil, err
	}
	op, err := c.Operation(ctx, id)
	if err != nil {
		return nil, err
	}
	if op == nil || op.ID != id.String() || op.Location != member {
		return nil, ErrClusterMember
	}
	if _, err := c.VerifyMemberEnrollment(ctx, member, enrollment); err != nil {
		return nil, err
	}
	return op, nil
}

// WaitOperationOnMember checks the originating enrollment on every read,
// including the terminal result. An error leaves the outcome unconfirmed.
func (c *Client) WaitOperationOnMember(ctx context.Context, member string, enrollment, id uuid.UUID) (*api.Operation, error) {
	return waitOperation(ctx, id, func(ctx context.Context, id uuid.UUID) (*api.Operation, error) {
		return c.OperationOnMember(ctx, member, enrollment, id)
	})
}


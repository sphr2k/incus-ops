package incusapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
		if item.Location != member || item.Name == "" || item.Type != "custom" || seen[item.Name] ||
			(item.Project != "" && item.Project != c.project) {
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
	if volume == nil || volume.Location != member || volume.Name != name || volume.Type != "custom" ||
		(volume.Project != "" && volume.Project != c.project) {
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

// ErrMemberUnenrolled reports a cluster member without an enrollment marker.
var ErrMemberUnenrolled = fmt.Errorf("%w: no %s", ErrClusterMember, enrollmentKey)

// GetMemberEnrollment reads a member's currently recorded enrollment.
func (c *Client) GetMemberEnrollment(ctx context.Context, name string) (uuid.UUID, error) {
	return c.EnsureMemberEnrollment(ctx, name, uuid.Nil, false)
}

// EnsureMemberEnrollment returns the enrollment marker of a cluster member,
// read through this client whether or not it is scoped to a member. A marked
// member keeps its marker; a want other than it fails closed. With create,
// an unmarked member receives want, or a new UUID when want is nil, and the
// marker is read back. Without create, an unmarked member fails.
func (c *Client) EnsureMemberEnrollment(ctx context.Context, name string, want uuid.UUID, create bool) (uuid.UUID, error) {
	if !c.clustered || !validMember.MatchString(name) {
		return uuid.Nil, ErrClusterMember
	}
	server := c.server.WithContext(ctx)
	member, etag, err := server.GetClusterMember(name)
	if err != nil {
		return uuid.Nil, err
	}
	if member == nil || member.ServerName != name {
		return uuid.Nil, ErrClusterMember
	}
	if current := member.Config[enrollmentKey]; current != "" {
		id, err := uuid.Parse(current)
		if err != nil || id == uuid.Nil || id.String() != current {
			return uuid.Nil, fmt.Errorf("%w: member %s carries a malformed %s", ErrClusterMember, name, enrollmentKey)
		}
		if want != uuid.Nil && want != id {
			return uuid.Nil, fmt.Errorf("%w: member %s carries %s %s, not %s", ErrClusterMember, name, enrollmentKey, id, want)
		}
		return id, nil
	}
	if !create {
		return uuid.Nil, fmt.Errorf("%w: member %s", ErrMemberUnenrolled, name)
	}
	if want == uuid.Nil {
		want = uuid.New()
	}
	put := member.Writable()
	put.Config = maps.Clone(put.Config)
	if put.Config == nil {
		put.Config = make(map[string]string)
	}
	put.Config[enrollmentKey] = want.String()
	// The ETag refuses the write if another writer marked the member since
	// the read; the next attempt then adopts or rejects that marker.
	if err := server.UpdateClusterMember(name, put, etag); err != nil {
		return uuid.Nil, fmt.Errorf("write %s on member %s: %w", enrollmentKey, name, err)
	}
	return c.EnsureMemberEnrollment(ctx, name, want, false)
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

// CheckMemberStartup makes the check that a cluster-mode runtime makes when
// it starts for its original member, through this client's endpoint: the
// member record is online with an address, the member answers at that
// address as itself under the pinned identity, and its inventory over pools
// passes CheckMemberInventory as a Cluster writer: other members' entries
// belong to them. It does not read the enrollment marker, which callers
// verify separately.
func (c *Client) CheckMemberStartup(ctx context.Context, name string, pools []string) error {
	if !c.clustered || !validMember.MatchString(name) || len(pools) == 0 {
		return ErrClusterMember
	}
	server := c.inventory
	if server == nil {
		server = c.server
	}
	record, _, err := server.WithContext(ctx).GetClusterMember(name)
	if err != nil {
		return errors.Join(ErrMemberUnavailable, err)
	}
	switch {
	case record == nil || record.ServerName != name:
		return ErrClusterMember
	case record.Status != "Online":
		return fmt.Errorf("%w: member %s is %s", ErrMemberUnavailable, name, record.Status)
	case record.URL == "":
		return fmt.Errorf("%w: member %s has no cluster address", ErrClusterMember, name)
	}
	endpoint := &Client{server: server, dial: c.dial, dialAt: c.dialAt, project: c.project, clustered: true}
	scoped, err := endpoint.scope(ctx, name, record.URL)
	if err != nil {
		return fmt.Errorf("member %s at %s: %w", name, record.URL, err)
	}
	defer scoped.server.Disconnect()
	// The runtime checks its original member through a Cluster writer,
	// which leaves the other members' instances and volumes to them.
	scoped.shared = true
	if err := (&Writer{Client: scoped}).CheckMemberInventory(ctx, pools); err != nil {
		return fmt.Errorf("member %s inventory: %w", name, err)
	}
	return nil
}

// ListIdentityInstances returns project-wide instance inventory, even for
// member writers. A member must never interpret its local list as the name
// namespace or use a partially rendered row to establish ownership.
func (c *Client) ListIdentityInstances(ctx context.Context) ([]api.Instance, error) {
	items, err := listInventory[api.Instance](ctx, c, "/1.0/instances", true)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if item.Name == "" || seen[item.Name] || item.Config == nil ||
			(item.Project != "" && item.Project != c.project) ||
			(c.clustered && !validMember.MatchString(item.Location)) {
			return nil, ErrUnsafeMutation
		}
		seen[item.Name] = true
	}
	return items, nil
}

// ListLocalCustomVolumes scopes evidence to the enrolled member when the
// caller writes through a member endpoint. Standalone volumes are pool-local.
func (w *Writer) ListLocalCustomVolumes(ctx context.Context, pool string, enrollment uuid.UUID) ([]api.StorageVolume, error) {
	if enrollment == uuid.Nil {
		return w.ListCustomVolumes(ctx, pool)
	}
	endpoint := &Client{server: w.inventoryServer(), project: w.project, clustered: w.clustered}
	return endpoint.ListEnrolledMemberCustomVolumes(ctx, w.member, enrollment, pool)
}

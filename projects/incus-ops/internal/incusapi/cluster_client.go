package incusapi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// ErrMemberUnavailable means an enrolled member is offline or did not answer.
// Only work on that member waits; the other members stay usable.
var ErrMemberUnavailable = errors.New("cluster member is unavailable")

// enrollmentKey is the operator-provisioned incarnation marker on a member.
const enrollmentKey = "user.incus-ops.enrollment"

// Cluster reaches one project on every enrolled member of a cluster.
// Inventory lists and the event stream use the pinned endpoint, where the
// database leader answers lists from its local database. Writes, single
// reads, volume files and image imports go to each member's own address,
// as for a member-scoped Client.
type Cluster struct {
	endpoint *Client
	names    []string
	members  map[string]*clusterMember
}

type clusterMember struct {
	enrollment uuid.UUID
	mu         sync.Mutex
	writer     *Writer
	err        error
}

// ConnectCluster verifies the pinned endpoint and opens one connection per
// enrolled member, with the same pin and client identity. A member that is
// offline, missing, replaced or answers as another member does not fail the
// cluster: ForMember and MemberErr report it, and ForMember retries it.
func ConnectCluster(ctx context.Context, config Config, members []manifest.MemberEnrollment) (*Cluster, error) {
	if config.ClusterMember != "" {
		return nil, ErrClusterMember
	}
	if _, err := manifest.NewEnrollmentIndex(members); err != nil {
		return nil, errors.Join(ErrClusterMember, err)
	}
	endpoint, err := Connect(ctx, config)
	if err != nil {
		return nil, err
	}
	if !endpoint.clustered {
		endpoint.Close()
		return nil, ErrClusterMember
	}
	c := &Cluster{endpoint: endpoint, members: make(map[string]*clusterMember, len(members))}
	for _, member := range members {
		if !validMember.MatchString(member.Name) {
			endpoint.Close()
			return nil, ErrClusterMember
		}
		c.names = append(c.names, member.Name)
		c.members[member.Name] = &clusterMember{enrollment: member.ID}
	}
	slices.Sort(c.names)
	for _, name := range c.names {
		_, _ = c.ForMember(ctx, name)
	}
	return c, nil
}

// Close releases the endpoint and every member connection. Writers returned
// by ForMember must not be used afterwards.
func (c *Cluster) Close() {
	for _, member := range c.members {
		member.mu.Lock()
		member.drop()
		member.mu.Unlock()
	}
	c.endpoint.Close()
}

// Endpoint is the unscoped client at the pinned endpoint. Its inventory
// lists are project-wide; it is not a writer for any member.
func (c *Cluster) Endpoint() *Client { return c.endpoint }

func (c *Cluster) Project() string { return c.endpoint.project }

// Members returns the enrolled member names in order.
func (c *Cluster) Members() []string { return slices.Clone(c.names) }

// Enrollments returns each enrolled member with its enrollment ID, by name.
func (c *Cluster) Enrollments() []manifest.MemberEnrollment {
	enrolled := make([]manifest.MemberEnrollment, 0, len(c.names))
	for _, name := range c.names {
		enrolled = append(enrolled, manifest.MemberEnrollment{Name: name, ID: c.members[name].enrollment})
	}
	return enrolled
}

// MemberErr reports why the last ForMember call for name failed, or nil.
func (c *Cluster) MemberErr(name string) error {
	member := c.members[name]
	if member == nil {
		return ErrClusterMember
	}
	member.mu.Lock()
	defer member.mu.Unlock()
	return member.err
}

// ListInstances reads every instance of the project through the endpoint.
// Callers attribute entries by Location; an unknown location is not coverage.
func (c *Cluster) ListInstances(ctx context.Context) ([]api.Instance, error) {
	return c.endpoint.ListInstances(ctx)
}

// ListCustomVolumes reads the pool's custom volumes on every member through
// the endpoint. Names are unique per member and pool, not project-wide.
func (c *Cluster) ListCustomVolumes(ctx context.Context, pool string) ([]api.StorageVolume, error) {
	return c.endpoint.ListCustomVolumes(ctx, pool)
}

// Subscribe streams the lifecycle events of all members from the endpoint.
func (c *Cluster) Subscribe(ctx context.Context, queueSize int) (*Subscription, error) {
	return c.endpoint.Subscribe(ctx, queueSize)
}

// ForMember returns the member-scoped writer for one enrolled member. Each
// call rereads the member record through the endpoint: it must still exist,
// carry its enrollment marker and be online. A changed address reconnects,
// and the new connection must answer as the member. The check is not atomic
// with the following write, so the writer keeps its placement preflights.
func (c *Cluster) ForMember(ctx context.Context, name string) (*Writer, error) {
	member := c.members[name]
	if member == nil {
		return nil, ErrClusterMember
	}
	member.mu.Lock()
	defer member.mu.Unlock()
	writer, err := c.connect(ctx, name, member)
	member.err = err
	return writer, err
}

func (c *Cluster) connect(ctx context.Context, name string, member *clusterMember) (*Writer, error) {
	record, _, err := c.endpoint.server.WithContext(ctx).GetClusterMember(name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		member.drop()
		return nil, errors.Join(ErrClusterMember, err)
	}
	if err != nil {
		return nil, err
	}
	if record == nil || record.ServerName != name || record.Config[enrollmentKey] != member.enrollment.String() {
		// Missing or replaced: the enrolled incarnation is gone.
		member.drop()
		return nil, ErrClusterMember
	}
	if record.Status != "Online" {
		return nil, ErrMemberUnavailable
	}
	var address string
	if name != c.endpoint.serverName {
		if record.URL == "" {
			return nil, ErrClusterMember
		}
		address = record.URL
	}
	if member.writer != nil && member.writer.memberURL == address {
		return member.writer, nil
	}
	member.drop()
	client, err := c.endpoint.scope(ctx, name, address)
	if err != nil {
		return nil, err
	}
	client.shared = true
	member.writer = &Writer{Client: client}
	return member.writer, nil
}

// drop closes the member's own connection. The endpoint stays open.
func (m *clusterMember) drop() {
	if m.writer != nil && m.writer.memberURL != "" {
		m.writer.server.Disconnect()
	}
	m.writer = nil
}

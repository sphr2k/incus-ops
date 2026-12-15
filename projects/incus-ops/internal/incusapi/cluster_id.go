package incusapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/google/uuid"
)

// ClusterIDKey stores the stable incus-ops identity of one Incus cluster or
// standalone server in cluster-wide server configuration. It is not a
// credential and never replaces TLS verification of the server. Incus shows
// only user.ui.* keys to callers without can_view_sensitive on the server, so
// the prefix keeps the ID readable for project-restricted reconcilers.
const ClusterIDKey = "user.ui.incus-ops.cluster-id"

var (
	// ErrClusterIDMissing means the server has no incus-ops cluster ID yet.
	ErrClusterIDMissing = errors.New("the Incus server has no " + ClusterIDKey)
	// ErrClusterIDInvalid means the stored cluster ID is not a canonical UUID.
	ErrClusterIDInvalid = errors.New("the Incus server has a malformed " + ClusterIDKey)
)

// ParseClusterID accepts only a canonical, lower-case, non-nil UUID.
func ParseClusterID(value string) (uuid.UUID, error) {
	if value == "" {
		return uuid.Nil, ErrClusterIDMissing
	}
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil || id.String() != value {
		return uuid.Nil, ErrClusterIDInvalid
	}
	return id, nil
}

// cluster returns the connection that reads cluster-wide server configuration.
func (c *Client) cluster() *incus.ProtocolIncus {
	if c.inventory != nil {
		return c.inventory
	}
	return c.server
}

// ClusterID reads the incus-ops cluster ID from GET /1.0 over the pinned,
// authenticated connection. It never creates the ID.
func (c *Client) ClusterID(ctx context.Context) (uuid.UUID, error) {
	info, _, err := c.cluster().WithContext(ctx).GetServer()
	if err != nil || info == nil {
		return uuid.Nil, errors.New("read the Incus cluster ID")
	}
	return ParseClusterID(info.Config[ClusterIDKey])
}

// ObserveClusterID reports whether bootstrap must create the cluster ID. The
// ETag participates in the reviewed plan, so a concurrent change stales it.
func (c *Client) ObserveClusterID(ctx context.Context) BootstrapObservation {
	info, tag, err := c.cluster().WithContext(ctx).GetServer()
	if err != nil || info == nil {
		return BootstrapObservation{Action: "blocked", Blocker: "server configuration is unavailable"}
	}
	value := info.Config[ClusterIDKey]
	_, err = ParseClusterID(value)
	switch {
	case errors.Is(err, ErrClusterIDMissing):
		return BootstrapObservation{Action: "create", Live: tag,
			Fields: []BootstrapFieldChange{{Field: ClusterIDKey, After: "generated UUID"}}}
	case err != nil:
		return BootstrapObservation{Action: "blocked", Blocker: "the cluster ID is malformed", Live: tag}
	}
	return BootstrapObservation{Action: "unchanged", Live: value}
}

// EnsureClusterID keeps a valid existing cluster ID and otherwise stores the
// proposed one. It patches only this key with an ETag guard, so member-local
// server settings are never rewritten. A malformed value fails closed. When
// another writer stored an ID first, that ID wins.
func (c *Client) EnsureClusterID(ctx context.Context, proposed uuid.UUID) (uuid.UUID, error) {
	if proposed == uuid.Nil {
		return uuid.Nil, ErrClusterIDInvalid
	}
	server := c.cluster().WithContext(ctx)
	info, tag, err := server.GetServer()
	if err != nil || info == nil {
		return uuid.Nil, errors.New("read the Incus cluster ID")
	}
	id, err := ParseClusterID(info.Config[ClusterIDKey])
	if !errors.Is(err, ErrClusterIDMissing) {
		return id, err
	}
	if !ExactETag(tag) {
		return uuid.Nil, errors.New("the Incus server configuration has no exact ETag")
	}
	patch := api.ServerPut{Config: api.ConfigMap{ClusterIDKey: proposed.String()}}
	if _, _, err := server.RawQuery(http.MethodPatch, "/1.0", patch, tag); err != nil {
		if id, readErr := c.ClusterID(ctx); readErr == nil {
			return id, nil
		}
		return uuid.Nil, fmt.Errorf("store %s; the identity needs permission to edit the server configuration: %w", ClusterIDKey, err)
	}
	return c.ClusterID(ctx)
}

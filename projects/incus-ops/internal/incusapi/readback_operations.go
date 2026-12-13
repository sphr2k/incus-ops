package incusapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
)

func (c *Client) Operation(ctx context.Context, id uuid.UUID) (*api.Operation, error) {
	if id == uuid.Nil {
		return nil, ErrUnsafeMutation
	}
	op, _, err := c.server.WithContext(ctx).GetOperation(id.String())
	return op, err
}

// NoActiveProjectOperations proves that the project operation index contains
// only terminal results. Incus 7.7 silently filters its index by authorization,
// so an empty result from a fine-grained identity is insufficient.
//
// A member client asks the unscoped cluster endpoint, without a target, so
// the index covers the operations of every member: a member's write may be
// tracked by the member that received it or by the one it was forwarded to.
func (c *Client) NoActiveProjectOperations(ctx context.Context) bool {
	if !c.AuthoritativeInventory(ctx) {
		return false
	}
	server := c.inventoryServer().WithContext(ctx)
	query := url.Values{"project": {c.project}, "recursion": {"1"}}
	response, _, err := server.RawQuery(http.MethodGet, "/1.0/operations?"+query.Encode(), nil, "")
	return err == nil && response != nil && terminalOperationInventory(response.Metadata)
}

// AuthoritativeInventory verifies the caller can see the complete native
// inventory where its project-wide lists are answered: the server itself, or
// the unscoped endpoint of a cluster member client, which must report itself
// clustered.
func (c *Client) AuthoritativeInventory(ctx context.Context) bool {
	return authoritativeInventory(c.inventoryServer().WithContext(ctx), c.clustered)
}

// inventoryServer answers project-wide inventory: the unscoped endpoint for a
// member client, else the client's own server.
func (c *Client) inventoryServer() *incus.ProtocolIncus {
	if c.inventory != nil {
		return c.inventory
	}
	return c.server
}

func authoritativeInventory(server incus.InstanceServer, clustered bool) bool {
	// Incus omits the config ETag when the caller cannot view the full
	// server configuration. Any public user.ui.* settings are insufficient.
	info, configETag, err := server.GetServer()
	if err != nil || info == nil || info.Auth != "trusted" || info.Public ||
		info.Environment.ServerClustered != clustered || info.AuthUserMethod != api.AuthenticationMethodTLS ||
		info.Config == nil || configETag == "" || !unrestrictedTLSRoute(info.Config) ||
		!validCertificateFingerprint(info.AuthUserName) {
		return false
	}
	cert, _, err := server.GetCertificate(info.AuthUserName)
	return err == nil && cert != nil && cert.Type == api.CertificateTypeClient &&
		cert.Fingerprint == info.AuthUserName && !cert.Restricted
}

func unrestrictedTLSRoute(config api.ConfigMap) bool {
	route := config["authorization.client.tls"]
	if route == "" {
		route = config["authorization.client.default"]
	}
	// The built-in route for unrestricted TLS is allow.
	return route == "" || route == "allow"
}

func validCertificateFingerprint(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func terminalOperationInventory(data json.RawMessage) bool {
	var groups map[string][]api.Operation
	if json.Unmarshal(data, &groups) != nil || groups == nil {
		return false
	}
	for name, operations := range groups {
		if operations == nil || (name != "success" && name != "failure" && name != "cancelled") {
			return false
		}
		for _, operation := range operations {
			id, err := uuid.Parse(operation.ID)
			if err != nil || id == uuid.Nil || !TerminalOperationStatus(operation.StatusCode) ||
				strings.ToLower(operation.StatusCode.String()) != name {
				return false
			}
		}
	}
	return true
}

// TerminalOperationStatus excludes invalid and unrecognized status codes.
func TerminalOperationStatus(status api.StatusCode) bool {
	return status == api.Success || status == api.Failure || status == api.Cancelled
}

// ProveProjectInstanceAbsent checks the project-wide name, not just its former
// cluster member. A filtered inventory or an inaccessible endpoint is not proof.
func (c *Client) ProveProjectInstanceAbsent(ctx context.Context, name string) bool {
	server := c.server
	if c.clustered {
		if c.inventory == nil {
			return false
		}
		server = c.inventory
	}
	scoped := server.WithContext(ctx)
	if !authoritativeInventory(scoped, c.clustered) {
		return false
	}
	instance, _, err := scoped.GetInstance(name)
	return ctx.Err() == nil && instance == nil && api.StatusErrorCheck(err, http.StatusNotFound)
}

// ProveProjectInstanceIdentityAbsent excludes a rename or a lingering copy
// before a caller discards the journal association. The native name check
// proves visibility; the project-wide list proves the identity is unclaimed.
func (c *Client) ProveProjectInstanceIdentityAbsent(ctx context.Context, name, incarnation, trackingID string) bool {
	if (incarnation == "" && trackingID == "") || !c.ProveProjectInstanceAbsent(ctx, name) {
		return false
	}
	items, err := c.ListIdentityInstances(ctx)
	if err != nil {
		return false
	}
	for _, item := range items {
		if item.Name == name || (incarnation != "" && item.Config["volatile.uuid"] == incarnation) ||
			(trackingID != "" && item.Config["user.incus-ops.resource-id"] == trackingID) {
			return false
		}
	}
	return true
}

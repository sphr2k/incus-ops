// Package incusapi exposes the read-only, project-scoped Incus transport used
// to observe resources. Inventory and coverage decisions belong to its caller.
package incusapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
)

const requestTimeout = 30 * time.Second

// Config pins one Incus server and selects an explicit Incus project. The
// client identity must also be authorized for that project on the server.
type Config struct {
	Endpoint      string
	Project       string
	ClusterMember string
	ServerCertPEM string
	ClientCertPEM string
	ClientKeyPEM  string
}

// Client provides concurrent, cancellable reads in one project. Close it once
// the caller no longer needs it and cancel subscriptions through their contexts.
type Client struct {
	server *incus.ProtocolIncus
	dial   func(context.Context) (*incus.ProtocolIncus, error)
	// dialAt opens the same pinned identity at another address of the cluster.
	dialAt func(context.Context, string) (*incus.ProtocolIncus, error)
	// memberURL is the scoped member's own API address when the endpoint is
	// another member. Everything but inventory reads goes there directly:
	// Incus imports images on the member that receives the request, and
	// volume files and instance operations live on that member.
	memberURL     string
	project       string
	clustered     bool
	serverName    string
	member        string
	inventory     *incus.ProtocolIncus
	architectures []string
	// shared marks a member client of a Cluster. The project spans several
	// members, so inventory lists keep this member's entries only, and the
	// Cluster owns the connections.
	shared bool

	defaultsMu    sync.Mutex
	imageDefaults map[string]api.ConfigMap
}

// Connect verifies the pinned server and checks that Incus trusts the client.
func Connect(ctx context.Context, config Config) (*Client, error) {
	client, err := connectProject(ctx, config)
	if err != nil {
		return nil, err
	}
	info, _, err := client.server.GetServer()
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("read Incus server information: %w", err)
	}
	if info.Auth != "trusted" || info.Public {
		client.Close()
		return nil, errors.New("client identity was not authenticated by Incus")
	}
	client.clustered, client.serverName, client.architectures = info.Environment.ServerClustered, info.Environment.ServerName, info.Environment.Architectures
	if config.ClusterMember == "" {
		return client, nil
	}
	member := config.ClusterMember
	if !validMember.MatchString(member) || !client.clustered {
		client.Close()
		return nil, ErrClusterMember
	}
	// The endpoint may be any member, for example the database leader,
	// which answers inventory reads from its local database. Writes and
	// single reads go to the scoped member's own address.
	var address string
	if client.serverName != member {
		own, _, err := client.server.WithContext(ctx).GetClusterMember(member)
		if err != nil || own == nil || own.URL == "" {
			client.Close()
			return nil, errors.Join(ErrClusterMember, err)
		}
		address = own.URL
	}
	scoped, err := client.scope(ctx, member, address)
	if err != nil {
		client.Close()
		return nil, errors.Join(ErrClusterMember, err)
	}
	return scoped, nil
}

// scope derives the client for one member from a verified, unscoped endpoint
// client. Inventory reads stay on the endpoint. Everything else goes to
// address, the member's own API URL, or through the endpoint when address is
// empty because the endpoint is that member. The member must answer as
// itself: a wrong answer is ErrClusterMember, no answer ErrMemberUnavailable.
func (c *Client) scope(ctx context.Context, member, address string) (*Client, error) {
	scoped := &Client{dial: c.dial, dialAt: c.dialAt, project: c.project, clustered: true, member: member, inventory: c.server}
	scoped.server, _ = c.server.UseTarget(member).(*incus.ProtocolIncus)
	if address != "" {
		direct, err := c.dialAt(ctx, address)
		if err != nil {
			return nil, errors.Join(ErrMemberUnavailable, err)
		}
		scoped.memberURL = address
		scoped.server, _ = direct.UseTarget(member).(*incus.ProtocolIncus)
	}
	target, _, err := scoped.server.WithContext(ctx).GetServer()
	switch {
	case err != nil:
		err = errors.Join(ErrMemberUnavailable, err)
	case target == nil || target.Environment.ServerName != member:
		err = ErrClusterMember
	}
	if err != nil {
		if address != "" {
			scoped.server.Disconnect()
		}
		return nil, err
	}
	scoped.serverName, scoped.architectures = target.Environment.ServerName, target.Environment.Architectures
	return scoped, nil
}

func connectProject(ctx context.Context, config Config) (*Client, error) {
	endpoint, err := url.Parse(config.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.ForceQuery ||
		endpoint.Fragment != "" || (endpoint.EscapedPath() != "" && endpoint.EscapedPath() != "/") {
		return nil, errors.New("endpoint must be an Incus HTTPS origin")
	}
	if config.Project == "" || strings.TrimSpace(config.Project) != config.Project {
		return nil, errors.New("an explicit Incus project is required")
	}
	if config.ClientCertPEM == "" || config.ClientKeyPEM == "" {
		return nil, errors.New("a client certificate and key are required")
	}

	block, rest := pem.Decode([]byte(config.ServerCertPEM))
	if block == nil || block.Type != "CERTIFICATE" || strings.TrimSpace(string(rest)) != "" {
		return nil, errors.New("one Incus server certificate PEM is required")
	}
	pin, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, errors.New("invalid Incus server certificate")
	}

	dial := func(ctx context.Context) (*incus.ProtocolIncus, error) {
		return newProjectClient(ctx, config, pin)
	}
	server, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	dialAt := func(ctx context.Context, endpoint string) (*incus.ProtocolIncus, error) {
		at := config
		at.Endpoint = endpoint
		return newProjectClient(ctx, at, pin)
	}
	return &Client{server: server, dial: dial, dialAt: dialAt, project: config.Project}, nil
}

type pinnedTransport struct{ base *http.Transport }

func (t pinnedTransport) Transport() *http.Transport { return t.base }

func (t pinnedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.base.RoundTrip(req)
}

func newProjectClient(ctx context.Context, config Config, pin *x509.Certificate) (*incus.ProtocolIncus, error) {
	httpClient := &http.Client{Timeout: requestTimeout}
	server, err := incus.ConnectIncusWithContext(ctx, config.Endpoint, &incus.ConnectionArgs{
		TLSClientCert: config.ClientCertPEM,
		TLSClientKey:  config.ClientKeyPEM,
		UserAgent:     "incus-ops",
		HTTPClient:    httpClient,
		SkipGetServer: true,
		SkipGetEvents: true,
		Proxy:         func(*http.Request) (*url.URL, error) { return nil, nil },
		TransportWrapper: func(transport *http.Transport) incus.HTTPTransporter {
			tlsConfig := transport.TLSClientConfig
			// Incus certificates may use a hostname other than the endpoint.
			// Authenticate the exact leaf during the handshake, before the
			// client certificate can be sent, for both REST and WebSocket.
			tlsConfig.InsecureSkipVerify = true
			tlsConfig.VerifyConnection = func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) == 0 || !state.PeerCertificates[0].Equal(pin) {
					return errors.New("server certificate does not match the Incus pin")
				}
				now := time.Now()
				if now.Before(pin.NotBefore) || now.After(pin.NotAfter) {
					return errors.New("pinned Incus server certificate is outside its validity period")
				}
				return nil
			}
			dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: requestTimeout}, Config: tlsConfig}
			transport.DialTLSContext = dialer.DialContext
			return pinnedTransport{transport}
		},
	})
	if err != nil {
		return nil, fmt.Errorf("configure Incus client: %w", err)
	}

	// The official client installs a redirect policy during construction.
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	server.RequireAuthenticated(true)
	scoped, ok := server.UseProject(config.Project).(*incus.ProtocolIncus)
	if !ok {
		server.Disconnect()
		return nil, errors.New("unexpected Incus client protocol")
	}
	return scoped, nil
}

func (c *Client) Close() {
	if c.shared {
		return
	}
	c.server.Disconnect()
	if c.memberURL != "" {
		c.inventory.Disconnect()
	}
}

// Project returns the project attached to every request made by this client.
func (c *Client) Project() string { return c.project }

// MemberScoped reports whether Connect verified an explicit cluster member.
func (c *Client) MemberScoped() bool { return c.member != "" }

func (c *Client) Clustered() bool { return c.clustered }

// ServerName returns the Incus server name reported by /1.0.
func (c *Client) ServerName() string { return c.serverName }

func (c *Client) GetProject(ctx context.Context) (*api.Project, error) {
	project, _, err := c.server.WithContext(ctx).GetProject(c.project)
	return project, err
}

func (c *Client) ListInstances(ctx context.Context) ([]api.Instance, error) {
	items, err := listInventory[api.Instance](ctx, c, "/1.0/instances", true)
	if err != nil {
		return nil, err
	}
	return memberItems(c, items, func(item api.Instance) string { return item.Location })
}

// memberItems applies the member scope to a project-wide inventory. In a
// single-member project a foreign entry is a scope violation, not an absence
// that permits a duplicate create. In a project that spans several members
// (a Cluster) the other members' entries are expected and left out. An entry
// without a valid location is a violation in both.
func memberItems[T any](c *Client, items []T, location func(T) string) ([]T, error) {
	if c.member == "" {
		return items, nil
	}
	kept := make([]T, 0, len(items))
	for _, item := range items {
		switch at := location(item); {
		case at == c.member:
			kept = append(kept, item)
		case c.shared && validMember.MatchString(at):
		default:
			return nil, ErrClusterMember
		}
	}
	return kept, nil
}

func (c *Client) GetInstance(ctx context.Context, name string) (*api.Instance, string, error) {
	instance, etag, err := c.server.WithContext(ctx).GetInstance(name)
	// Incus can return EOF if the response ends as the caller cancels.
	if cause := ctx.Err(); err != nil && cause != nil {
		return nil, "", cause
	}
	if err == nil && c.member != "" && (instance == nil || instance.Location != c.member) {
		return nil, "", ErrClusterMember
	}
	return instance, etag, err
}

func (c *Client) GetInstanceState(ctx context.Context, name string) (*api.InstanceState, error) {
	state, _, err := c.server.WithContext(ctx).GetInstanceState(name)
	if cause := ctx.Err(); err != nil && cause != nil {
		return nil, cause
	}
	return state, err
}

func (c *Client) ListCustomVolumes(ctx context.Context, pool string) ([]api.StorageVolume, error) {
	if !c.server.HasExtension("storage") {
		return nil, errors.New("server is missing the Incus storage API extension")
	}
	items, err := listInventory[api.StorageVolume](ctx, c, "/1.0/storage-pools/"+url.PathEscape(pool)+"/volumes/custom", true)
	if err != nil {
		return nil, err
	}
	return memberItems(c, items, func(item api.StorageVolume) string { return item.Location })
}

func (c *Client) GetCustomVolume(ctx context.Context, pool, name string) (*api.StorageVolume, string, error) {
	volume, etag, err := c.server.WithContext(ctx).GetStoragePoolVolume(pool, "custom", name)
	if err == nil && c.member != "" && (volume == nil || volume.Location != c.member) {
		return nil, "", ErrClusterMember
	}
	return volume, etag, err
}

func (c *Client) ListProfiles(ctx context.Context) ([]api.Profile, error) {
	return listInventory[api.Profile](ctx, c, "/1.0/profiles", true)
}

func (c *Client) GetProfile(ctx context.Context, name string) (*api.Profile, string, error) {
	return c.server.WithContext(ctx).GetProfile(name)
}

func (c *Client) ListNetworks(ctx context.Context) ([]api.Network, error) {
	return c.server.WithContext(ctx).GetNetworks()
}

func (c *Client) ListNetworkNames(ctx context.Context) ([]string, error) {
	if !c.server.HasExtension("network") {
		return nil, errors.New("server is missing the Incus network API extension")
	}
	const path = "/1.0/networks"
	links, err := listInventory[string](ctx, c, path, false)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(links))
	for _, link := range links {
		address, err := url.Parse(link)
		if err != nil || address.IsAbs() || address.Host != "" || address.Fragment != "" {
			return nil, errors.New("invalid Incus network inventory link")
		}
		name, found := strings.CutPrefix(address.Path, path+"/")
		if !found || name == "" || strings.Contains(name, "/") {
			return nil, errors.New("invalid Incus network inventory link")
		}
		names = append(names, name)
	}
	return names, nil
}

func listInventory[T any](ctx context.Context, c *Client, path string, recursive bool) ([]T, error) {
	query := url.Values{"project": {c.project}}
	if recursive {
		query.Set("recursion", "1")
	}
	server := c.server
	// For a member-scoped project, a foreign entry is a scope violation,
	// not an absence that permits a duplicate create.
	if c.inventory != nil {
		server = c.inventory
	}
	return queryInventory[T](ctx, server, path, query)
}

func queryInventory[T any](ctx context.Context, server *incus.ProtocolIncus, path string, query url.Values) ([]T, error) {
	response, _, err := server.WithContext(ctx).RawQuery(http.MethodGet, path+"?"+query.Encode(), nil, "")
	if err != nil {
		return nil, err
	}

	if response == nil {
		return nil, errors.New("missing Incus inventory response")
	}

	// The SDK's typed lists can normalize null metadata to an empty slice.
	// Only an actual empty array is evidence of an empty native inventory.
	var items []T
	if err := json.Unmarshal(response.Metadata, &items); err != nil {
		return nil, err
	}
	if items == nil {
		return nil, errors.New("null Incus inventory metadata")
	}
	return items, nil
}

func (c *Client) GetNetwork(ctx context.Context, name string) (*api.Network, string, error) {
	return c.server.WithContext(ctx).GetNetwork(name)
}

// ReadCustomVolumeFile reads an immutable, world-readable file from the selected project.
func (c *Client) ReadCustomVolumeFile(ctx context.Context, pool, volume, path string, limit int64) ([]byte, error) {
	body, info, err := c.server.WithContext(ctx).GetStorageVolumeFile(pool, "custom", volume, path)
	if err != nil {
		return nil, err
	}
	if body != nil {
		defer func() { _ = body.Close() }()
	}
	if body == nil || info == nil || info.Type != "file" || info.Mode&0777 != 0444 {
		return nil, errors.New("unsafe custom volume file")
	}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("unreadable custom volume file")
	}
	return data, nil
}

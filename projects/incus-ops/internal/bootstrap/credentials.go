package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// credentialMode is the mode of every file of the credentials volume, as
// bootstrap publishes it: readable by the reconciler's user only.
const credentialMode = 0400

// CredentialConnection is how the operator reaches Incus, the same way
// incusops_bootstrap does. The certificate and key are the operator's own
// identity, not the reconciler's.
type CredentialConnection struct {
	Endpoint, Project, ClusterMember      string
	ServerCert, OperatorCert, OperatorKey string // absolute files on the runner
}

// CredentialSpec is the desired content of the ops-credentials volume
// (ADR-044). Paths are absolute files on the runner; their contents are never
// returned to OpenTofu.
type CredentialSpec struct {
	ClientCert, ClientKey, GitToken string
	Providers                       map[string]string // provider name -> token file
}

// CredentialFile is one file of the volume. Name is relative to the volume
// root, for example "incus-client.crt" or "providers/doppler".
type CredentialFile struct {
	Name string
	Data []byte
}

// Files reads every file of the spec. The caller clears the returned data.
func (s CredentialSpec) Files() ([]CredentialFile, error) {
	var files []CredentialFile
	fail := func(err error) ([]CredentialFile, error) {
		for _, file := range files {
			clear(file.Data)
		}
		return nil, err
	}
	add := func(name, filename string, private bool) error {
		data, err := readInput(filename, private)
		if err != nil {
			return fmt.Errorf("input for %s: %w", name, err)
		}
		files = append(files, CredentialFile{Name: name, Data: data})
		return nil
	}
	if err := add(manifest.IncusClientCertFile, s.ClientCert, false); err != nil {
		return fail(err)
	}
	if err := add(manifest.IncusClientKeyFile, s.ClientKey, true); err != nil {
		return fail(err)
	}
	if s.GitToken != "" {
		if err := add(manifest.GitTokenFile, s.GitToken, true); err != nil {
			return fail(err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Providers)) {
		if !manifest.ValidName(name) {
			return fail(fmt.Errorf("provider name %q is not a valid file name", name))
		}
		if err := add(manifest.ProviderTokenFile(name), s.Providers[name], true); err != nil {
			return fail(err)
		}
	}
	return files, nil
}

// CredentialDigests maps each file name to the SHA-256 of its content.
func CredentialDigests(files []CredentialFile) map[string]string {
	digests := make(map[string]string, len(files))
	for _, file := range files {
		digests[file.Name] = digestOf(file.Data)
	}
	return digests
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// credentialVolume is the subset of the custom-volume file API that the
// credentials use. incusapi.BootstrapVolume implements it.
type credentialVolume interface {
	Read(ctx context.Context, name string, uid, gid uint32, mode, limit int) ([]byte, error)
	Replace(ctx context.Context, name string, uid, gid uint32, mode int, data []byte) error
	Remove(ctx context.Context, name string) error
	Directory(ctx context.Context, name string, uid, gid uint32, mode int) error
}

// currentDigests returns the digests of the named files that exist. A missing
// file has no entry, so drift shows as a difference.
func currentDigests(ctx context.Context, volume credentialVolume, uid, gid uint32, names []string) (map[string]string, error) {
	digests := map[string]string{}
	for _, name := range names {
		data, err := volume.Read(ctx, "/"+name, uid, gid, credentialMode, maxInput)
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read credential %s: %w", name, err)
		}
		digests[name] = digestOf(data)
		clear(data)
	}
	return digests, nil
}

// syncCredentials writes the desired files whose content differs from the
// volume, and removes the provider files of previous that are no longer
// desired. It returns the names it wrote or removed.
func syncCredentials(ctx context.Context, volume credentialVolume, uid, gid uint32, desired []CredentialFile, previous []string) ([]string, error) {
	names := make([]string, 0, len(desired))
	for _, file := range desired {
		names = append(names, file.Name)
	}
	current, err := currentDigests(ctx, volume, uid, gid, names)
	if err != nil {
		return nil, err
	}
	var changed []string
	providersReady := false
	for _, file := range desired {
		if current[file.Name] == digestOf(file.Data) {
			continue
		}
		if strings.HasPrefix(file.Name, manifest.ProvidersDirectory+"/") && !providersReady {
			if err := volume.Directory(ctx, "/"+manifest.ProvidersDirectory, uid, gid, 0700); err != nil {
				return changed, fmt.Errorf("prepare credential directory: %w", err)
			}
			providersReady = true
		}
		if err := volume.Replace(ctx, "/"+file.Name, uid, gid, credentialMode, file.Data); err != nil {
			return changed, fmt.Errorf("write credential %s: %w", file.Name, err)
		}
		changed = append(changed, file.Name)
	}
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
	}
	for _, name := range previous {
		if !strings.HasPrefix(name, manifest.ProvidersDirectory+"/") || wanted[name] {
			continue
		}
		if err := volume.Remove(ctx, "/"+name); err != nil {
			return changed, fmt.Errorf("remove credential %s: %w", name, err)
		}
		changed = append(changed, name)
	}
	return changed, nil
}

// restartRequired reports whether the reconciler must restart for the changed
// files. It reads the client certificate, key and Git token once at start.
// Provider tokens are read on every fetch and need no restart.
func restartRequired(changed []string) bool {
	return slices.ContainsFunc(changed, func(name string) bool {
		return name == manifest.IncusClientCertFile || name == manifest.IncusClientKeyFile || name == manifest.GitTokenFile
	})
}

// Credentials is an authenticated handle on the ops-credentials volume of a
// bootstrapped deployment and on the reconciler that mounts it.
type Credentials struct {
	client     *incusapi.Client
	writer     *incusapi.Writer
	volume     credentialVolume
	reconciler string
	uid, gid   uint32
}

// OpenCredentials connects to Incus and finds the reconciler that mounts the
// credentials volume. Without one, bootstrap has not run yet.
func OpenCredentials(ctx context.Context, conn CredentialConnection) (*Credentials, error) {
	pin, err := readInput(conn.ServerCert, false)
	if err != nil {
		return nil, fmt.Errorf("read the Incus server pin: %w", err)
	}
	cert, err := readInput(conn.OperatorCert, false)
	if err != nil {
		return nil, fmt.Errorf("read the operator certificate: %w", err)
	}
	defer clear(cert)
	key, err := readInput(conn.OperatorKey, true)
	if err != nil {
		return nil, fmt.Errorf("read the operator key: %w", err)
	}
	defer clear(key)
	client, err := incusapi.Connect(ctx, incusapi.Config{
		Endpoint: conn.Endpoint, Project: conn.Project, ClusterMember: conn.ClusterMember,
		ServerCertPEM: string(pin), ClientCertPEM: string(cert), ClientKeyPEM: string(key),
	})
	if errors.Is(err, incusapi.ErrClusterMember) {
		return nil, errors.New("the cluster member is invalid, the server is not clustered or the member does not answer through the endpoint")
	}
	if err != nil {
		return nil, fmt.Errorf("could not authenticate to the Incus endpoint: %w", err)
	}
	credentials, err := openCredentials(ctx, client)
	if err != nil {
		client.Close()
		return nil, err
	}
	return credentials, nil
}

func openCredentials(ctx context.Context, client *incusapi.Client) (*Credentials, error) {
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		return nil, err
	}
	instances, err := client.ListInstances(ctx)
	if err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}
	var host *api.Instance
	for i := range instances {
		mount, ok := instances[i].Devices[manifest.CredentialsVolume]
		if !ok || mount["path"] != manifest.CredentialsMount || mount["source"] != manifest.CredentialsVolume {
			continue
		}
		if host != nil {
			return nil, errors.New("more than one instance mounts the credentials volume")
		}
		host = &instances[i]
	}
	if host == nil {
		return nil, fmt.Errorf("volume %s is not mounted by a reconciler: run incusops_bootstrap first", manifest.CredentialsVolume)
	}
	owner, err := uuid.Parse(host.Config[incusapi.BootstrapOwnerKey])
	if err != nil {
		return nil, errors.New("the credentials reconciler has no bootstrap owner")
	}
	uid, uidErr := strconv.ParseUint(host.Config["oci.uid"], 10, 32)
	gid, gidErr := strconv.ParseUint(host.Config["oci.gid"], 10, 32)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 {
		return nil, errors.New("the credentials reconciler has no verifiable user")
	}
	pool := host.Devices[manifest.CredentialsVolume]["pool"]
	volume, err := writer.RetainedBootstrapVolume(ctx, pool, manifest.CredentialsVolume, owner)
	if err != nil {
		return nil, fmt.Errorf("volume %s is not usable: run incusops_bootstrap first: %w", manifest.CredentialsVolume, err)
	}
	return &Credentials{
		client: client, writer: writer, volume: volume,
		reconciler: host.Name, uid: uint32(uid), gid: uint32(gid),
	}, nil
}

// Close releases the Incus connection.
func (c *Credentials) Close() {
	c.client.Close()
}

// Digests returns the digests of the named files that exist on the volume.
func (c *Credentials) Digests(ctx context.Context, names []string) (map[string]string, error) {
	return currentDigests(ctx, c.volume, c.uid, c.gid, names)
}

// Sync makes the volume hold the desired files. previous names the files the
// resource managed before, so that removed providers are cleaned up. It
// restarts the reconciler only when its certificate, key or Git token changed.
func (c *Credentials) Sync(ctx context.Context, desired []CredentialFile, previous []string) error {
	changed, err := syncCredentials(ctx, c.volume, c.uid, c.gid, desired, previous)
	if err != nil {
		return err
	}
	if !restartRequired(changed) {
		return nil
	}
	id, err := c.writer.ChangePower(ctx, c.reconciler, "restart")
	if err != nil {
		return fmt.Errorf("restart %s: %w", c.reconciler, err)
	}
	op, err := c.writer.WaitOperation(ctx, id)
	if err != nil {
		return fmt.Errorf("restart %s: %w", c.reconciler, err)
	}
	if op.StatusCode != api.Success {
		return fmt.Errorf("restart %s failed", c.reconciler)
	}
	return nil
}

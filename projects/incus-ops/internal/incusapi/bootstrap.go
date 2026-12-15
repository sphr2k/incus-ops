package incusapi

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/google/uuid"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/initartifact"
)

const (
	BootstrapOwnerKey    = "user.incus-ops.bootstrap-owner"
	BootstrapIdentityKey = "user.incus-ops.bootstrap-identity"
	BootstrapBinary      = "/ko-app/incus-ops"
	RuntimeBinary        = "/ko-app/incus-ops-runtime"
	MaxBootstrapBinary   = 128 << 20
)

var ErrBootstrapResource = errors.New("cannot verify the bootstrap resource or its ownership")

// BootstrapVolume can only be obtained for an owned, project-local volume.
type BootstrapVolume struct {
	writer     *Writer
	pool, name string
}

func (w *Writer) BootstrapVolume(ctx context.Context, pool, name string, owner uuid.UUID, identity string, create bool) (BootstrapVolume, error) {
	if !ociFingerprint.MatchString(identity) {
		return BootstrapVolume{}, ErrBootstrapResource
	}
	return w.bootstrapVolume(ctx, pool, name, owner, identity, create)
}

// EnsureBootstrapVolumeRoot provisions a volume for a role mount as bootstrap
// does: the owned volume is created if it is missing, and its root directory
// gets the role's owner and mode. Contents are never touched, and a root that
// already has the attributes is left as it is.
func (w *Writer) EnsureBootstrapVolumeRoot(ctx context.Context, pool, name string, owner uuid.UUID, identity string, uid, gid uint32, mode int) error {
	volume, err := w.BootstrapVolume(ctx, pool, name, owner, identity, true)
	if err != nil {
		return err
	}
	return volume.Directory(ctx, "/", uid, gid, mode)
}

// RetainedBootstrapVolume keeps the stable bootstrap owner across management
// releases. The immutable creation identity is older than the current release.
func (w *Writer) RetainedBootstrapVolume(ctx context.Context, pool, name string, owner uuid.UUID) (BootstrapVolume, error) {
	return w.bootstrapVolume(ctx, pool, name, owner, "", false)
}

func (w *Writer) bootstrapVolume(ctx context.Context, pool, name string, owner uuid.UUID, identity string, create bool) (BootstrapVolume, error) {
	if owner == uuid.Nil || !strings.HasPrefix(name, "ops-") ||
		w.CheckVolumeProject(ctx) != nil || !w.server.HasExtension("file_storage_volume") {
		return BootstrapVolume{}, ErrBootstrapResource
	}
	live, _, err := w.GetCustomVolume(ctx, pool, name)
	if create && api.StatusErrorCheck(err, http.StatusNotFound) {
		_, createErr := w.CreateVolume(ctx, pool, api.StorageVolumesPost{
			Name: name, Type: "custom", ContentType: "filesystem",
			StorageVolumePut: api.StorageVolumePut{Config: api.ConfigMap{
				BootstrapOwnerKey: owner.String(), BootstrapIdentityKey: identity, "security.shifted": "true",
			}},
		})
		live, _, err = w.GetCustomVolume(ctx, pool, name)
		if err != nil {
			return BootstrapVolume{}, errors.Join(ErrBootstrapResource, createErr)
		}
	}
	if err != nil || live == nil || live.Name != name || live.Type != "custom" ||
		live.ContentType != "filesystem" || live.Config[BootstrapOwnerKey] != owner.String() ||
		!ociFingerprint.MatchString(live.Config[BootstrapIdentityKey]) ||
		(identity != "" && live.Config[BootstrapIdentityKey] != identity) || live.Config["security.shifted"] != "true" ||
		(live.Project != "" && live.Project != w.Project()) {
		return BootstrapVolume{}, ErrBootstrapResource
	}
	return BootstrapVolume{writer: w, pool: pool, name: name}, nil
}

func (v BootstrapVolume) stat(ctx context.Context, name string) (io.ReadCloser, *incus.InstanceFileResponse, error) {
	return v.writer.server.WithContext(ctx).GetStorageVolumeFile(v.pool, "custom", v.name, name)
}

func bootstrapAttributes(info *incus.InstanceFileResponse, kind string, uid, gid uint32, mode int) bool {
	return info != nil && info.Type == kind && info.UID == int64(uid) && info.GID == int64(gid) && info.Mode&07777 == mode
}

func safeBootstrapPath(name string) bool {
	return path.IsAbs(name) && path.Clean(name) == name && !strings.ContainsAny(name, "\\\x00\r\n")
}

// Directory ensures a directory has the expected permissions before mounting
// the volume. Owners of directories already in use are never changed.
func (v BootstrapVolume) Directory(ctx context.Context, name string, uid, gid uint32, mode int) error {
	if !safeBootstrapPath(name) {
		return ErrBootstrapResource
	}
	body, info, err := v.stat(ctx, name)
	if body != nil {
		_ = body.Close()
	}
	if err == nil && bootstrapAttributes(info, "directory", uid, gid, mode) {
		return nil
	}
	if err != nil && !api.StatusErrorCheck(err, http.StatusNotFound) {
		return ErrBootstrapResource
	}
	current, _, err := v.writer.GetCustomVolume(ctx, v.pool, v.name)
	if err != nil || current == nil || len(current.UsedBy) != 0 {
		return ErrBootstrapResource
	}
	server := v.writer.server.WithContext(ctx)
	if name != "/" {
		if err := server.CreateStorageVolumeFile(v.pool, "custom", v.name, name, incus.InstanceFileArgs{
			Content: strings.NewReader(""), Type: "directory", UID: int64(uid), GID: int64(gid), Mode: mode,
		}); err != nil {
			return ErrBootstrapResource
		}
	} else {
		fs, err := server.GetStoragePoolVolumeFileSFTP(v.pool, "custom", v.name)
		if err != nil {
			return ErrBootstrapResource
		}
		defer func() { _ = fs.Close() }()
		if fs.Chown(name, int(uid), int(gid)) != nil || fs.Chmod(name, os.FileMode(mode)) != nil {
			return ErrBootstrapResource
		}
	}
	body, info, err = v.stat(ctx, name)
	if body != nil {
		_ = body.Close()
	}
	if err != nil || !bootstrapAttributes(info, "directory", uid, gid, mode) {
		return ErrBootstrapResource
	}
	return nil
}

// AppendDirectory creates a new root-owned directory or verifies an existing
// one. It never rewrites another path, including a directory already mounted.
func (v BootstrapVolume) AppendDirectory(ctx context.Context, name string) error {
	if !safeBootstrapPath(name) || name == "/" || path.Dir(name) != "/" {
		return ErrBootstrapResource
	}
	body, info, err := v.stat(ctx, name)
	if body != nil {
		_ = body.Close()
	}
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		_ = v.writer.server.WithContext(ctx).CreateStorageVolumeFile(v.pool, "custom", v.name, name, incus.InstanceFileArgs{
			Content: strings.NewReader(""), Type: "directory", UID: 0, GID: 0, Mode: 0755,
		})
		body, info, err = v.stat(ctx, name)
		if body != nil {
			_ = body.Close()
		}
	}
	if err != nil || !bootstrapAttributes(info, "directory", 0, 0, 0755) {
		return ErrBootstrapResource
	}
	return nil
}

func (v BootstrapVolume) Read(ctx context.Context, name string, uid, gid uint32, mode, limit int) ([]byte, error) {
	if !safeBootstrapPath(name) {
		return nil, ErrBootstrapResource
	}
	body, info, err := v.stat(ctx, name)
	if body != nil {
		defer func() { _ = body.Close() }()
	}
	if err != nil {
		return nil, err
	}
	if body == nil || !bootstrapAttributes(info, "file", uid, gid, mode) {
		return nil, ErrBootstrapResource
	}
	data, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, ErrBootstrapResource
	}
	return data, nil
}

// Publish writes an immutable file with its final mode before making it visible.
func (v BootstrapVolume) Publish(ctx context.Context, name string, uid, gid uint32, mode int, data []byte) error {
	existing, err := v.Read(ctx, name, uid, gid, mode, len(data))
	if err == nil {
		defer clear(existing)
		if bytes.Equal(existing, data) {
			return nil
		}
		return ErrBootstrapResource
	}
	if !api.StatusErrorCheck(err, http.StatusNotFound) {
		return ErrBootstrapResource
	}
	return v.write(ctx, name, uid, gid, mode, data)
}

// Replace atomically replaces a small mutable file, such as a pin file a
// running guest rereads, unless it already holds data with these attributes.
// The guest only ever sees the old or the new content.
func (v BootstrapVolume) Replace(ctx context.Context, name string, uid, gid uint32, mode int, data []byte) error {
	if existing, err := v.Read(ctx, name, uid, gid, mode, len(data)); err == nil {
		defer clear(existing)
		if bytes.Equal(existing, data) {
			return nil
		}
	}
	return v.write(ctx, name, uid, gid, mode, data)
}

// Remove deletes a file if it exists.
func (v BootstrapVolume) Remove(ctx context.Context, name string) error {
	if !safeBootstrapPath(name) || name == "/" {
		return ErrBootstrapResource
	}
	body, info, err := v.stat(ctx, name)
	if body != nil {
		_ = body.Close()
	}
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return nil
	}
	if err != nil || info == nil || info.Type != "file" {
		return ErrBootstrapResource
	}
	fs, err := v.writer.server.WithContext(ctx).GetStoragePoolVolumeFileSFTP(v.pool, "custom", v.name)
	if err != nil {
		return ErrBootstrapResource
	}
	defer func() { _ = fs.Close() }()
	if fs.Remove(name) != nil {
		return ErrBootstrapResource
	}
	return nil
}

func (v BootstrapVolume) write(ctx context.Context, name string, uid, gid uint32, mode int, data []byte) error {
	if !safeBootstrapPath(name) || name == "/" {
		return ErrBootstrapResource
	}
	fs, err := v.writer.server.WithContext(ctx).GetStoragePoolVolumeFileSFTP(v.pool, "custom", v.name)
	if err != nil {
		return ErrBootstrapResource
	}
	defer func() { _ = fs.Close() }()
	temporary := path.Join(path.Dir(name), ".bootstrap-"+uuid.NewString())
	file, err := fs.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return ErrBootstrapResource
	}
	defer func() { _ = fs.Remove(temporary) }()
	if file.Chmod(os.FileMode(mode)) != nil || file.Chown(int(uid), int(gid)) != nil {
		_ = file.Close()
		return ErrBootstrapResource
	}
	_, writeErr := file.Write(data)
	var syncErr error
	if _, ok := fs.HasExtension("fsync@openssh.com"); ok {
		syncErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return ErrBootstrapResource
	}
	// POSIX rename replaces an existing target atomically; plain SFTP
	// rename may refuse one.
	rename := fs.Rename
	if _, ok := fs.HasExtension("posix-rename@openssh.com"); ok {
		rename = fs.PosixRename
	}
	if rename(temporary, name) != nil {
		return ErrBootstrapResource
	}
	existing, err := v.Read(ctx, name, uid, gid, mode, len(data))
	defer clear(existing)
	if err != nil || !bytes.Equal(existing, data) {
		return ErrBootstrapResource
	}
	return nil
}

func (w *Writer) ReadBootstrapBinary(ctx context.Context, name string) ([]byte, error) {
	return w.readManagementFile(ctx, name, BootstrapBinary, MaxBootstrapBinary, true)
}

// VerifyBootstrapInit checks the dedicated artifact from the pinned imported
// image through the native file API, without executing anything in the guest.
func (w *Writer) VerifyBootstrapInit(ctx context.Context, instance string) error {
	_, err := w.readInit(ctx, instance)
	return err
}

// readInit reads the init executable and its packaged digest from a
// management instance and returns the bytes only if they match.
func (w *Writer) readInit(ctx context.Context, instance string) ([]byte, error) {
	digest, err := w.readManagementFile(ctx, instance, initartifact.DigestPath, 65, false)
	if err != nil {
		return nil, initartifact.ErrArtifact
	}
	binary, err := w.readManagementFile(ctx, instance, initartifact.Path, initartifact.MaxBytes, true)
	if err != nil {
		return nil, initartifact.ErrArtifact
	}
	if err := initartifact.Verify(binary, digest); err != nil {
		return nil, err
	}
	return binary, nil
}

func (w *Writer) readManagementFile(ctx context.Context, instance, path string, limit int64, executable bool) ([]byte, error) {
	body, info, err := w.server.WithContext(ctx).GetInstanceFile(instance, path)
	if body != nil {
		defer func() { _ = body.Close() }()
	}
	if err != nil || body == nil || info == nil || info.Type != "file" || (executable && info.Mode&0111 == 0) {
		return nil, ErrBootstrapResource
	}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || len(data) == 0 || int64(len(data)) > limit {
		return nil, ErrBootstrapResource
	}
	return data, nil
}

func (w *Writer) EnsureBootstrapGuestMount(ctx context.Context, name, target string) error {
	if !safeBootstrapPath(target) || !strings.HasPrefix(target, "/ops-") {
		return ErrBootstrapResource
	}
	if err := w.checkInstanceMember(ctx, name); err != nil {
		return err
	}
	body, info, err := w.server.WithContext(ctx).GetInstanceFile(name, target)
	if body != nil {
		_ = body.Close()
	}
	if err == nil && bootstrapAttributes(info, "directory", 0, 0, 0755) {
		return nil
	}
	if !api.StatusErrorCheck(err, http.StatusNotFound) {
		return ErrBootstrapResource
	}
	return w.server.WithContext(ctx).CreateInstanceFile(name, target, incus.InstanceFileArgs{
		Content: strings.NewReader(""), Type: "directory", Mode: 0755, UID: 0, GID: 0,
	})
}

// RemoveManagementWorker removes only the owned, stopped upgrade helper. Its
// persistent state lives on a custom volume that this call cannot remove.
func (w *Writer) RemoveManagementWorker(ctx context.Context, name string, owner uuid.UUID, revision string) (uuid.UUID, error) {
	if name != "ops-management-upgrade" || owner == uuid.Nil || revision == "" {
		return uuid.Nil, ErrUnsafeMutation
	}
	live, _, err := w.GetInstance(ctx, name)
	if err != nil {
		return uuid.Nil, err
	}
	if live == nil || live.Name != name || live.Type != string(api.InstanceTypeContainer) || live.StatusCode != api.Stopped ||
		live.Config[BootstrapOwnerKey] != owner.String() || live.Config["user.incus-ops.upgrade-revision"] != revision {
		return uuid.Nil, ErrBootstrapResource
	}
	return operationID(w.server.WithContext(ctx).DeleteInstance(name))
}

// RemoveMemberBroker removes only an owned, stopped member broker on the
// writer's member, so that it can be created again from another release. Its
// control, state, socket and exchange volumes are custom volumes this call
// cannot remove.
func (w *Writer) RemoveMemberBroker(ctx context.Context, name string, owner uuid.UUID) (uuid.UUID, error) {
	if !strings.HasPrefix(name, "ops-broker-") || owner == uuid.Nil {
		return uuid.Nil, ErrUnsafeMutation
	}
	if err := w.checkInstanceMember(ctx, name); err != nil {
		return uuid.Nil, err
	}
	live, _, err := w.GetInstance(ctx, name)
	if err != nil {
		return uuid.Nil, err
	}
	if live == nil || live.Name != name || live.Type != string(api.InstanceTypeContainer) || live.StatusCode != api.Stopped ||
		live.Config[BootstrapOwnerKey] != owner.String() {
		return uuid.Nil, ErrBootstrapResource
	}
	return operationID(w.server.WithContext(ctx).DeleteInstance(name))
}

// ProbeBrokerControl executes only the pinned management binary's read-only
// readiness command. No shell, output recording, or credential transport.
func (w *Writer) ProbeBrokerControl(ctx context.Context, instance string, uid, gid uint32, epoch uuid.UUID) (bool, error) {
	if instance == "" || uid == 0 || gid == 0 || epoch == uuid.Nil {
		return false, ErrBootstrapResource
	}
	if err := w.checkInstanceMember(ctx, instance); err != nil {
		return false, err
	}
	op, err := w.server.WithContext(ctx).ExecInstance(instance, api.InstanceExecPost{
		Command: []string{BootstrapBinary, "broker", "ready", "-control-dir", "/ops-broker-control", "-epoch", epoch.String()},
		User:    uid, Group: gid,
	}, nil)
	id, err := operationID(op, err)
	if err != nil {
		return false, err
	}
	result, err := w.WaitOperation(ctx, id)
	if err != nil {
		return false, err
	}
	code, ok := result.Metadata["return"].(float64)
	return result.StatusCode == api.Success && ok && code == 0, nil
}

// BrokerControlTCPProbe configures the read-only TCP/mTLS broker readiness probe.
type BrokerControlTCPProbe struct {
	URL        string
	Deployment uuid.UUID
	Member     uuid.UUID
	CertPath   string
	KeyPath    string
	CAPath     string
	BrokerPins []string
	SelfSigned bool
}

func (p BrokerControlTCPProbe) Valid() bool {
	u, err := url.Parse(p.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if p.Deployment == uuid.Nil || p.Member == uuid.Nil || len(p.BrokerPins) == 0 {
		return false
	}
	files := []string{p.CertPath, p.KeyPath, p.CAPath}
	if p.SelfSigned {
		if p.CertPath != "" || p.CAPath != "" {
			return false
		}
		files = []string{p.KeyPath}
	}
	for _, file := range files {
		if !path.IsAbs(file) || path.Clean(file) != file {
			return false
		}
	}
	for _, pin := range p.BrokerPins {
		if len(pin) != 64 {
			return false
		}
		raw, err := hex.DecodeString(pin)
		if err != nil || len(raw) != 32 {
			return false
		}
		allZero := true
		for _, b := range raw {
			if b != 0 {
				allZero = false
				break
			}
		}
		if allZero {
			return false
		}
	}
	return true
}

// ProbeBrokerControlTCP executes the pinned management binary's read-only
// readiness probe against the enrolled broker's private ConnectRPC TCP/mTLS endpoint.
func (w *Writer) ProbeBrokerControlTCP(ctx context.Context, instance string, uid, gid uint32, epoch uuid.UUID, probe BrokerControlTCPProbe) (bool, error) {
	if instance == "" || uid == 0 || gid == 0 || epoch == uuid.Nil || !probe.Valid() {
		return false, ErrBootstrapResource
	}
	if err := w.checkInstanceMember(ctx, instance); err != nil {
		return false, err
	}
	cmd := []string{
		BootstrapBinary, "broker", "ready",
		"-control-url", probe.URL,
		"-control-deployment", probe.Deployment.String(),
		"-control-member", probe.Member.String(),
	}
	if probe.SelfSigned {
		cmd = append(cmd, "-control-self-signed-key", probe.KeyPath)
	} else {
		cmd = append(cmd, "-control-tls-cert", probe.CertPath, "-control-tls-key", probe.KeyPath, "-control-server-ca", probe.CAPath)
	}
	for _, pin := range probe.BrokerPins {
		cmd = append(cmd, "-control-broker-pin", pin)
	}
	cmd = append(cmd, "-epoch", epoch.String())
	op, err := w.server.WithContext(ctx).ExecInstance(instance, api.InstanceExecPost{
		Command: cmd,
		User:    uid, Group: gid,
	}, nil)
	id, err := operationID(op, err)
	if err != nil {
		return false, err
	}
	result, err := w.WaitOperation(ctx, id)
	if err != nil {
		return false, err
	}
	code, ok := result.Metadata["return"].(float64)
	return result.StatusCode == api.Success && ok && code == 0, nil
}

// MaterializeInstance runs the already-mounted incus-ops-init binary in bounded
// materialize mode inside a running container as its workload UID/GID.
func (w *Writer) MaterializeInstance(ctx context.Context, instance string, uid, gid uint32, contractPath string) error {
	if instance == "" || contractPath == "" {
		return ErrBootstrapResource
	}
	if err := w.checkInstanceMember(ctx, instance); err != nil {
		return err
	}
	op, err := w.server.WithContext(ctx).ExecInstance(instance, api.InstanceExecPost{
		Command: []string{"/ops-init/incus-ops-init", "materialize", "-contract", contractPath},
		User:    uid, Group: gid,
	}, nil)
	id, err := operationID(op, err)
	if err != nil {
		return err
	}
	result, err := w.WaitOperation(ctx, id)
	if err != nil {
		return err
	}
	code, ok := result.Metadata["return"].(float64)
	if result.StatusCode != api.Success || !ok || code != 0 {
		return ErrBootstrapResource
	}
	return nil
}

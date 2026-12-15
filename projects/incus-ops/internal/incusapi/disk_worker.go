package incusapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

const diskWorkerStage = "/ops-image-stage"
const diskWorkerUID = 65532

type DiskWorkerConfig struct {
	Fingerprint string
	Pool        string
	Network     string
	Origins     []string
}

func (cfg DiskWorkerConfig) Enabled() bool {
	return cfg.Fingerprint != "" || cfg.Pool != "" || cfg.Network != "" || len(cfg.Origins) != 0
}

func (cfg DiskWorkerConfig) Valid() bool {
	return ociFingerprint.MatchString(cfg.Fingerprint) && cfg.SettingsValid()
}

// SettingsValid reports whether the worker settings are complete. The
// fingerprint may still be empty: the runtime derives it from its own
// instance (see WithReconcilerFingerprint). A set fingerprint must be a digest.
func (cfg DiskWorkerConfig) SettingsValid() bool {
	if (cfg.Fingerprint != "" && !ociFingerprint.MatchString(cfg.Fingerprint)) || cfg.Pool == "" || cfg.Network == "" || len(cfg.Origins) == 0 {
		return false
	}
	for _, origin := range cfg.Origins {
		host, err := url.Parse(origin)
		if err != nil || host.Scheme != "https" || host.Hostname() == "" || host.User != nil ||
			host.Path != "" || host.RawQuery != "" || host.ForceQuery || host.Fragment != "" ||
			origin != "https://"+strings.ToLower(host.Host) {
			return false
		}
	}
	return true
}

// WithReconcilerFingerprint returns cfg with the fingerprint of the release
// image that the reconciler instance named reconciler runs. An explicit
// fingerprint is kept. If the instance or its image cannot be read, cfg is
// returned without a fingerprint, so the worker stays unconfigured.
func (w *Writer) WithReconcilerFingerprint(ctx context.Context, cfg DiskWorkerConfig, reconciler string) DiskWorkerConfig {
	if cfg.Fingerprint != "" || reconciler == "" {
		return cfg
	}
	live, _, err := w.GetInstance(ctx, reconciler)
	if err != nil || live == nil || live.Name != reconciler || !ociFingerprint.MatchString(live.Config["volatile.base_image"]) {
		return cfg
	}
	cfg.Fingerprint = live.Config["volatile.base_image"]
	return cfg
}

// PrepareDiskWorker uses a dedicated root volume and no inherited profiles,
// trusting only the operator-pinned local worker image and egress network.
// A member-scoped writer runs the worker on its member: the worker is
// created there with the member as target, and its files, power and
// removal go to the member's own address.
func (w *Writer) PrepareDiskWorker(ctx context.Context, cfg DiskWorkerConfig, owner uuid.UUID, image manifest.ImageSpec,
	authorize func(context.Context) error,
) (string, func(), error) {
	if !cfg.Valid() || owner == uuid.Nil || authorize == nil || image.Source.Disk == nil {
		return "", nil, fmt.Errorf("%w: worker configuration valid=%t owner set=%t", ErrDiskImage, cfg.Valid(), owner != uuid.Nil)
	}
	disk := image.Source.Disk
	source, err := url.Parse(disk.URL)
	if err != nil || source.Scheme != "https" || !slices.Contains(cfg.Origins, "https://"+strings.ToLower(source.Host)) {
		return "", nil, fmt.Errorf("%w: download origin %q is not allowed", ErrDiskImage, "https://"+strings.ToLower(source.Host))
	}
	if err := w.LocalOCIImage(ctx, cfg.Fingerprint, "", false); err != nil {
		return "", nil, fmt.Errorf("%w: worker image: %w", ErrDiskImage, err)
	}
	network, _, err := w.GetNetwork(ctx, cfg.Network)
	if err != nil || network == nil || !network.Managed || (network.Type != "bridge" && network.Type != "ovn") {
		return "", nil, fmt.Errorf("%w: worker network %q is not a managed bridge or ovn network (%v)", ErrDiskImage, cfg.Network, err)
	}

	name, put, err := w.diskWorkerPlan(cfg, owner, image)
	if err != nil {
		return "", nil, err
	}
	return w.prepareImageWorker(ctx, cfg.Fingerprint, name, put, diskWorkerUID,
		map[string]int64{"metadata.tar.gz": 1 << 20, "rootfs.img": 8 << 30}, nil, authorize)
}

func (w *Writer) prepareImageWorker(ctx context.Context, fingerprint, name string, put api.InstancePut, uid uint32,
	files map[string]int64, setup func(context.Context, string) error, authorize func(context.Context) error,
) (string, func(), error) {
	live, _, err := w.GetInstance(ctx, name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		if err := authorize(ctx); err != nil {
			return "", nil, err
		}
		id, createErr := w.CreateInstance(ctx, api.InstancesPost{Name: name, Type: api.InstanceTypeContainer,
			InstancePut: put, Source: api.InstanceSource{Type: "image", Fingerprint: fingerprint}})
		if createErr != nil || !w.diskWorkerOperation(ctx, id) {
			return "", nil, fmt.Errorf("%w: worker create operation", ErrDiskImage)
		}
		live, _, err = w.GetInstance(ctx, name)
	}
	if err != nil || !diskWorkerMatches(live, name, fingerprint, put) {
		return "", nil, fmt.Errorf("%w: worker ownership or configuration", ErrDiskImage)
	}
	cleanup := func() {
		withdraw, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		w.removeDiskWorker(withdraw, name, fingerprint, put)
	}
	if live.StatusCode == api.Stopped {
		if body, err := w.openDiskWorkerFile(ctx, name, "metadata.tar.gz", uid); err == nil {
			_ = body.Close()
		} else if api.StatusErrorCheck(err, http.StatusNotFound) {
			if err := w.startDiskWorker(ctx, name, uid, setup, authorize); err != nil {
				return "", cleanup, err
			}
		} else {
			return "", cleanup, fmt.Errorf("%w: worker result probe", ErrDiskImage)
		}
	}
	if err := w.waitDiskWorker(ctx, name, fingerprint, put); err != nil {
		return "", cleanup, err
	}
	dir, err := os.MkdirTemp("", "incus-ops-image-")
	if err != nil {
		return "", cleanup, ErrDiskImage
	}
	release := func() {
		_ = os.RemoveAll(dir)
		cleanup()
	}
	for file, limit := range files {
		if err := w.copyDiskWorkerFile(ctx, name, dir, file, uid, limit); err != nil {
			return "", release, fmt.Errorf("%w: worker did not publish %s", ErrDiskImage, file)
		}
	}
	return dir, release, nil
}

// RemovePreparedDiskWorker retires a completed worker after the journal
// confirmed an existing native import, including after a lost response.
func (w *Writer) RemovePreparedDiskWorker(ctx context.Context, cfg DiskWorkerConfig, owner uuid.UUID, image manifest.ImageSpec) {
	if name, put, err := w.diskWorkerPlan(cfg, owner, image); err == nil {
		w.removeDiskWorker(ctx, name, cfg.Fingerprint, put)
	}
}

func (w *Writer) removeDiskWorker(ctx context.Context, name, fingerprint string, put api.InstancePut) {
	current, _, err := w.GetInstance(ctx, name)
	if err != nil || !diskWorkerMatches(current, name, fingerprint, put) || current.StatusCode != api.Stopped {
		return
	}
	id, err := operationID(w.server.WithContext(ctx).DeleteInstance(name))
	if err == nil {
		_ = w.diskWorkerOperation(ctx, id)
	}
}

func (w *Writer) diskWorkerPlan(cfg DiskWorkerConfig, owner uuid.UUID, image manifest.ImageSpec) (string, api.InstancePut, error) {
	if image.Source.Disk == nil || owner == uuid.Nil || !cfg.Valid() {
		return "", api.InstancePut{}, ErrDiskImage
	}
	disk := image.Source.Disk
	args := []string{BootstrapBinary, "prepare-disk", "--worker", "--staging", diskWorkerStage,
		"--url", disk.URL, "--sha256", disk.SHA256, "--compression", disk.Compression,
		"--architecture", image.Architecture, "--allowed-origins", strings.Join(cfg.Origins, ",")}
	identity, err := json.Marshal(w.workerIdentity(owner, cfg, args))
	if err != nil {
		return "", api.InstancePut{}, ErrDiskImage
	}
	sum := sha256.Sum256(identity)
	name := "ops-image-" + hex.EncodeToString(sum[:24])
	put := api.InstancePut{
		Config: api.ConfigMap{BootstrapOwnerKey: owner.String(), "user.incus-ops.disk-worker": hex.EncodeToString(sum[:]),
			"boot.autostart": "false", "security.privileged": "false", "security.nesting": "false",
			"security.guestapi": "false", "security.idmap.isolated": "true", "limits.memory": "512MiB",
			"limits.cpu": "1", "oci.uid": "65532", "oci.gid": "65532",
			"oci.entrypoint": shellquote.Join(args...), "oci.cwd": "/"},
		Devices: api.DevicesMap{
			"root": {"type": "disk", "path": "/", "pool": cfg.Pool},
			"eth0": {"type": "nic", "network": cfg.Network, "name": "eth0"},
		},
		Profiles: []string{},
	}
	return name, put, nil
}

// workerIdentity names what a worker is for. Instance names are
// project-wide, so a member-scoped worker also names its member: the same
// import on two members gets two workers instead of one name that only one
// member can hold.
func (w *Writer) workerIdentity(parts ...any) []any {
	identity := append([]any{w.Project()}, parts...)
	if w.member != "" {
		identity = append(identity, w.member)
	}
	return identity
}

func diskWorkerMatches(live *api.Instance, name, fingerprint string, put api.InstancePut) bool {
	if live == nil || live.Name != name || live.Type != string(api.InstanceTypeContainer) || live.Ephemeral ||
		len(live.Profiles) != 0 || !reflect.DeepEqual(live.ExpandedDevices, put.Devices) ||
		live.Config["volatile.base_image"] != fingerprint || live.Config["image.type"] != "oci" {
		return false
	}
	for key, value := range put.Config {
		if live.ExpandedConfig[key] != value {
			return false
		}
	}
	for key := range live.ExpandedConfig {
		if strings.HasPrefix(key, "raw.") {
			return false
		}
	}
	return true
}

func (w *Writer) diskWorkerOperation(ctx context.Context, id uuid.UUID) bool {
	limit, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	operation, err := w.WaitOperation(limit, id)
	return err == nil && operation != nil && operation.StatusCode == api.Success
}

func (w *Writer) startDiskWorker(ctx context.Context, name string, uid uint32, setup func(context.Context, string) error,
	authorize func(context.Context) error,
) error {
	client := w.server.WithContext(ctx)
	body, info, err := client.GetInstanceFile(name, diskWorkerStage)
	if body != nil {
		_ = body.Close()
	}
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		if err := authorize(ctx); err != nil {
			return err
		}
		err = client.CreateInstanceFile(name, diskWorkerStage, incus.InstanceFileArgs{
			Content: strings.NewReader(""), Type: "directory", Mode: 0700, UID: int64(uid), GID: int64(uid),
		})
	} else if err == nil {
		if !bootstrapAttributes(info, "directory", uid, uid, 0700) {
			return fmt.Errorf("%w: worker staging directory identity", ErrDiskImage)
		}
		if len(info.Entries) != 0 {
			// A stopped worker with partial files cannot accumulate another
			// download on the same volume. Its caller retires the owned worker.
			return fmt.Errorf("%w: incomplete worker output", ErrDiskImage)
		}
	}
	if err != nil {
		return fmt.Errorf("%w: worker staging directory creation", ErrDiskImage)
	}
	if err := authorize(ctx); err != nil {
		return err
	}
	if setup != nil {
		if err := setup(ctx, name); err != nil {
			return err
		}
		if err := authorize(ctx); err != nil {
			return err
		}
	}
	id, err := w.ChangePower(ctx, name, "start")
	if err != nil || !w.diskWorkerOperation(ctx, id) {
		return fmt.Errorf("%w: worker start operation", ErrDiskImage)
	}
	return nil
}

func (w *Writer) waitDiskWorker(ctx context.Context, name, fingerprint string, put api.InstancePut) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		live, _, err := w.GetInstance(ctx, name)
		if err != nil || !diskWorkerMatches(live, name, fingerprint, put) {
			return fmt.Errorf("%w: the worker instance changed or disappeared (%v)", ErrDiskImage, err)
		}
		if live.StatusCode == api.Stopped {
			return nil
		}
		if live.StatusCode != api.Running {
			return fmt.Errorf("%w: worker status %s", ErrDiskImage, live.Status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (w *Writer) openDiskWorkerFile(ctx context.Context, name, file string, uid uint32) (io.ReadCloser, error) {
	body, info, err := w.server.WithContext(ctx).GetInstanceFile(name, diskWorkerStage+"/result/"+file)
	if err == nil && body != nil && bootstrapAttributes(info, "file", uid, uid, 0600) {
		return body, nil
	}
	if body != nil {
		_ = body.Close()
	}
	return nil, errors.Join(ErrDiskImage, err)
}

func (w *Writer) copyDiskWorkerFile(ctx context.Context, name, dir, file string, uid uint32, limit int64) error {
	body, err := w.openDiskWorkerFile(ctx, name, file, uid)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	target, err := os.OpenFile(filepath.Join(dir, file), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	size, err := io.Copy(target, io.LimitReader(body, limit+1))
	closeErr := target.Close()
	if err != nil || closeErr != nil || size == 0 || size > limit {
		return ErrDiskImage
	}
	return nil
}

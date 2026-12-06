package reconcile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/initartifact"
	"github.com/sphr2k/incus-ops/internal/initwrap"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	wrapperTarget  = "/ops-init"
	contractTarget = "/ops-launch"
	socketTarget   = "/ops-socket"
	contractFile   = "contract.json"
	wrapperCommand = wrapperTarget + "/incus-ops" + wrapperArgs
	initFilename   = "incus-ops-init"
	wrapperArgs    = " init -contract " + contractTarget + "/" + contractFile
)

var (
	ErrLaunch        = errors.New("secret launch contract or native attachment is unavailable")
	ErrLaunchVolumes = fmt.Errorf("launch volumes cannot be verified: %w", ErrLaunch)
	ErrLaunchFile    = fmt.Errorf("launch contract file cannot be verified: %w", ErrLaunch)
	ErrLaunchMount   = fmt.Errorf("launch mount targets are unavailable: %w", ErrLaunch)
	launchVolumeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

// LaunchConfig refers to volumes prepared by bootstrap in the workload project.
// ContractDir is the reconciler's writable mount of the Contracts volume.
type LaunchConfig struct {
	Pool, Wrapper, Contracts, Sockets, ContractDir string
	Init                                           *InitPayload
}

// InitPayload is verified from the current pinned management image.
type InitPayload struct {
	Owner  uuid.UUID
	Binary []byte
}

func (cfg LaunchConfig) Enabled() bool { return cfg != (LaunchConfig{}) }

func (cfg LaunchConfig) valid() bool {
	return launchVolumeName.MatchString(cfg.Pool) && launchVolumeName.MatchString(cfg.Wrapper) &&
		launchVolumeName.MatchString(cfg.Contracts) && launchVolumeName.MatchString(cfg.Sockets) &&
		cfg.Wrapper != cfg.Contracts && cfg.Wrapper != cfg.Sockets && cfg.Contracts != cfg.Sockets &&
		filepath.IsAbs(cfg.ContractDir) && filepath.Clean(cfg.ContractDir) == cfg.ContractDir && cfg.ContractDir != string(os.PathSeparator)
}

type LaunchVolumes struct {
	publishMu sync.Mutex
	cfg       LaunchConfig
	root      *os.Root
	lock      *os.File
}

func OpenLaunchVolumes(cfg LaunchConfig) (*LaunchVolumes, error) {
	if !cfg.valid() {
		return nil, ErrLaunch
	}
	root, err := os.OpenRoot(cfg.ContractDir)
	if err != nil {
		return nil, ErrLaunch
	}
	lock, err := policy.LockWriter(root)
	if err != nil {
		_ = root.Close()
		return nil, ErrLaunch
	}
	return &LaunchVolumes{cfg: cfg, root: root, lock: lock}, nil
}

func (v *LaunchVolumes) Close() error {
	return errors.Join(v.lock.Close(), v.root.Close())
}

func contractDirectory(launch journal.Launch) string {
	return launch.BindingID + "-" + string(launch.Contract)
}

func (v *LaunchVolumes) openDirectory(launch journal.Launch, create bool) (*os.Root, error) {
	if !policy.ValidBindingID(launch.BindingID) || !policy.ValidDigest(string(launch.Contract)) {
		return nil, ErrLaunch
	}
	name := contractDirectory(launch)
	if create {
		err := v.root.Mkdir(name, 0700)
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, ErrLaunch
		}
	}
	info, err := v.root.Lstat(name)
	if err != nil || !info.IsDir() || (info.Mode().Perm() != 0755 && info.Mode().Perm() != 0700) {
		return nil, ErrLaunch
	}
	root, err := v.root.OpenRoot(name)
	if err != nil {
		return nil, ErrLaunch
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, ErrLaunch
	}
	if info.Mode().Perm() == 0700 {
		if err := root.Chmod(".", 0755); err != nil {
			_ = root.Close()
			return nil, ErrLaunch
		}
	}
	return root, nil
}

func (v *LaunchVolumes) publish(launch journal.Launch, data []byte) error {
	if journal.Hash(data) != launch.Contract {
		return ErrLaunch
	}
	root, err := v.openDirectory(launch, true)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	current, err := policy.ReadFile(root, contractFile, initwrap.MaxContractBytes)
	if errors.Is(err, fs.ErrNotExist) {
		if err := policy.WriteFile(root, contractFile, data, 0444); err != nil {
			return ErrLaunch
		}
	} else if err != nil || journal.Hash(current) != launch.Contract {
		return ErrLaunch
	}
	// Persist the creation of the immutable directory before journaling it.
	parent, err := v.root.Open(".")
	if err != nil {
		return ErrLaunch
	}
	if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
		return ErrLaunch
	}
	return nil
}

func (v *LaunchVolumes) read(ctx context.Context, native *incusapi.Writer, launch journal.Launch) (initwrap.Contract, error) {
	var contract initwrap.Contract
	path := "/" + contractDirectory(launch) + "/" + contractFile
	data, err := native.ReadCustomVolumeFile(ctx, v.cfg.Pool, v.cfg.Contracts, path, initwrap.MaxContractBytes)
	if err != nil || journal.Hash(data) != launch.Contract {
		return contract, ErrLaunch
	}
	contract, err = initwrap.DecodeContract(data)
	if err != nil || contract.BindingID != launch.BindingID || contract.MinGeneration != launch.Generation ||
		contract.Socket != socketTarget+"/"+policy.SocketFile {
		return initwrap.Contract{}, ErrLaunch
	}
	return contract, nil
}

func wrapperDirectory(digest journal.Digest) string {
	return "init-" + string(digest)
}

func launchCommand(launch journal.Launch) string {
	if launch.Wrapper == "" {
		return wrapperCommand
	}
	return wrapperTarget + "/" + initFilename + wrapperArgs
}

func (v *LaunchVolumes) provisionWrapper(ctx context.Context, native *incusapi.Writer) (journal.Digest, error) {
	init := v.cfg.Init
	if init == nil {
		return "", nil
	}
	v.publishMu.Lock()
	defer v.publishMu.Unlock()
	volume, err := native.RetainedBootstrapVolume(ctx, v.cfg.Pool, v.cfg.Wrapper, init.Owner)
	if err != nil {
		return "", initartifact.ErrArtifact
	}
	digest := journal.Hash(init.Binary)
	directory := "/" + wrapperDirectory(digest)
	if err := volume.AppendDirectory(ctx, directory); err != nil {
		return "", initartifact.ErrArtifact
	}
	if err := volume.Publish(ctx, directory+"/"+initFilename, 0, 0, 0755, init.Binary); err != nil {
		return "", initartifact.ErrArtifact
	}
	return digest, nil
}

func (v *LaunchVolumes) verifyWrapper(ctx context.Context, native *incusapi.Writer, launch journal.Launch) error {
	if launch.Wrapper == "" {
		return nil
	}
	if v.cfg.Init == nil {
		return initartifact.ErrArtifact
	}
	volume, err := native.RetainedBootstrapVolume(ctx, v.cfg.Pool, v.cfg.Wrapper, v.cfg.Init.Owner)
	if err != nil {
		return initartifact.ErrArtifact
	}
	data, err := volume.Read(ctx, "/"+wrapperDirectory(launch.Wrapper)+"/"+initFilename, 0, 0, 0755, initartifact.MaxBytes)
	if err != nil || journal.Hash(data) != launch.Wrapper {
		return initartifact.ErrArtifact
	}
	return nil
}

func (v *LaunchVolumes) devices(launch journal.Launch) api.DevicesMap {
	device := func(source, path string) map[string]string {
		return map[string]string{"type": "disk", "pool": v.cfg.Pool, "source": source, "path": path, "readonly": "true"}
	}
	wrapper := v.cfg.Wrapper
	if launch.Wrapper != "" {
		wrapper += "/" + wrapperDirectory(launch.Wrapper)
	}
	return api.DevicesMap{
		"ops-init":   device(wrapper, wrapperTarget),
		"ops-launch": device(v.cfg.Contracts+"/"+contractDirectory(launch), contractTarget),
		"ops-socket": device(v.cfg.Sockets+"/"+launch.BindingID, socketTarget),
	}
}

func launchPathConflict(target string) bool {
	target = path.Clean(target)
	if target != "/" && (target == policy.SecretDirectory || strings.HasPrefix(target, policy.SecretDirectory+"/") || strings.HasPrefix(policy.SecretDirectory, target+"/")) {
		return true
	}
	for _, reserved := range []string{wrapperTarget, contractTarget, socketTarget} {
		if target == reserved || strings.HasPrefix(target, reserved+"/") {
			return true
		}
	}
	return false
}

func matchesLaunch(instance *api.Instance, expected api.DevicesMap, command string) bool {
	if instance == nil || instance.ExpandedConfig["oci.entrypoint"] != command ||
		instance.ExpandedConfig["boot.autostart"] != "false" {
		return false
	}
	for name, device := range expected {
		if !maps.Equal(instance.ExpandedDevices[name], device) {
			return false
		}
	}
	for name, device := range instance.ExpandedDevices {
		if expected[name] == nil && launchPathConflict(device["path"]) {
			return false
		}
	}
	return true
}

func (v *LaunchVolumes) validateNative(ctx context.Context, native *incusapi.Writer) error {
	if err := native.CheckVolumeProject(ctx); err != nil {
		return ErrLaunchVolumes
	}
	for _, name := range []string{v.cfg.Wrapper, v.cfg.Contracts, v.cfg.Sockets} {
		volume, _, err := native.GetCustomVolume(ctx, v.cfg.Pool, name)
		if err != nil || volume == nil || volume.Type != "custom" || volume.ContentType != "filesystem" ||
			!slices.Contains([]string{"true", "1"}, volume.Config["security.shifted"]) {
			return ErrLaunchVolumes
		}
	}
	return nil
}

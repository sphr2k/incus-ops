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
	"runtime"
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
// Init holds the verified init executable per Incus architecture; the
// reconciler's own is under LocalArchitecture.
type LaunchConfig struct {
	Pool, Wrapper, Contracts, Sockets, ContractDir string
	Init                                           map[string]*InitPayload
}

// InitPayload is verified from the current pinned management image.
type InitPayload struct {
	Owner  uuid.UUID
	Binary []byte
}

func (cfg LaunchConfig) Enabled() bool {
	return cfg.Pool != "" || cfg.Wrapper != "" || cfg.Contracts != "" || cfg.Sockets != "" || cfg.ContractDir != "" || len(cfg.Init) != 0
}

func (cfg LaunchConfig) validVolumes() bool {
	return launchVolumeName.MatchString(cfg.Pool) && launchVolumeName.MatchString(cfg.Wrapper) &&
		launchVolumeName.MatchString(cfg.Contracts) && launchVolumeName.MatchString(cfg.Sockets) &&
		cfg.Wrapper != cfg.Contracts && cfg.Wrapper != cfg.Sockets && cfg.Contracts != cfg.Sockets
}

func (cfg LaunchConfig) valid() bool {
	return cfg.validVolumes() &&
		filepath.IsAbs(cfg.ContractDir) && filepath.Clean(cfg.ContractDir) == cfg.ContractDir && cfg.ContractDir != string(os.PathSeparator)
}

// LocalArchitecture is the reconciler's own platform in Incus naming: the
// architecture of the init executable that initartifact.Read returns.
func LocalArchitecture() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "arm":
		return "armv7l"
	case "386":
		return "i686"
	default:
		return runtime.GOARCH
	}
}

// LaunchVolumes stages launch artifacts on one member. The reconciler's own
// member writes contracts through its local mount; another member has no
// mount, and member holds the writer whose file API reaches its volumes.
type LaunchVolumes struct {
	publishMu sync.Mutex
	cfg       LaunchConfig
	init      *InitPayload
	root      *os.Root
	lock      *os.File
	member    *incusapi.Writer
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
	return &LaunchVolumes{cfg: cfg, init: cfg.Init[LocalArchitecture()], root: root, lock: lock}, nil
}

// OpenMemberLaunchVolumes stages launch artifacts on a member other than the
// reconciler's own through member, that member's writer. Contracts and the
// init wrapper are written and read back through the volume file API, and
// the wrapper is the verified payload for the member's architecture. Without
// that payload the member cannot launch: the legacy wrapper is refused there.
// localMember names the reconciler's own member, which stages through
// OpenLaunchVolumes and its writer-locked mount and is refused here.
//
// The remote path needs no writer lock: every contract and wrapper lives in
// a content-addressed directory, is written to a temporary name and renamed
// into place, and an existing file with other bytes is never replaced.
func OpenMemberLaunchVolumes(cfg LaunchConfig, member *incusapi.Writer, localMember string) (*LaunchVolumes, error) {
	if !cfg.validVolumes() || member == nil || !member.MemberScoped() || localMember == "" || member.ServerName() == localMember {
		return nil, ErrLaunch
	}
	init := cfg.Init[member.Architecture()]
	if init == nil || init.Owner == uuid.Nil || len(init.Binary) == 0 {
		return nil, errors.Join(ErrLaunch, initartifact.ErrArtifact)
	}
	return &LaunchVolumes{cfg: cfg, init: init, member: member}, nil
}

// PrepareMember creates and verifies the member's wrapper, contract and
// socket volumes. Wrapper and contracts are root-owned 0755, written only
// through the file API; the socket root belongs to the member's broker.
// identity marks volumes it creates, as bootstrap's release identity does.
func (v *LaunchVolumes) PrepareMember(ctx context.Context, identity string, brokerUID, brokerGID uint32) error {
	if v.member == nil || brokerUID == 0 || brokerGID == 0 {
		return ErrLaunch
	}
	if err := v.member.EnsureLaunchVolumes(ctx, v.cfg.Pool, v.init.Owner, identity, []incusapi.LaunchVolume{
		{Name: v.cfg.Wrapper, Mode: 0755},
		{Name: v.cfg.Contracts, Mode: 0755},
		{Name: v.cfg.Sockets, UID: brokerUID, GID: brokerGID, Mode: 0700},
	}); err != nil {
		return errors.Join(ErrLaunchVolumes, err)
	}
	return v.validateNative(ctx, v.member)
}

// target is the writer for this member's volumes: its own writer for a
// remote member, otherwise the caller's.
func (v *LaunchVolumes) target(native *incusapi.Writer) *incusapi.Writer {
	if v.member != nil {
		return v.member
	}
	return native
}

// refuseLegacy rejects the unversioned /incus-ops wrapper on a remote
// member, which bootstrap never staged there.
func (v *LaunchVolumes) refuseLegacy(launch journal.Launch) error {
	if v.member != nil && launch.Wrapper == "" {
		return errors.Join(ErrLaunch, initartifact.ErrArtifact)
	}
	return nil
}

func (v *LaunchVolumes) Close() error {
	if v.root == nil {
		return nil
	}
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

func (v *LaunchVolumes) publish(ctx context.Context, launch journal.Launch, data []byte) error {
	if journal.Hash(data) != launch.Contract {
		return ErrLaunch
	}
	if v.member != nil {
		return v.publishRemote(ctx, launch, data)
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

// publishRemote writes the immutable contract through the member's file API:
// a root-owned 0755 binding directory and a root-owned 0444 contract file.
// An existing contract with other bytes is never replaced.
func (v *LaunchVolumes) publishRemote(ctx context.Context, launch journal.Launch, data []byte) error {
	if !policy.ValidBindingID(launch.BindingID) || !policy.ValidDigest(string(launch.Contract)) {
		return ErrLaunch
	}
	v.publishMu.Lock()
	defer v.publishMu.Unlock()
	volume, err := v.member.RetainedBootstrapVolume(ctx, v.cfg.Pool, v.cfg.Contracts, v.init.Owner)
	if err != nil {
		return ErrLaunch
	}
	directory := "/" + contractDirectory(launch)
	if err := volume.AppendDirectory(ctx, directory); err != nil {
		return ErrLaunch
	}
	if err := volume.Publish(ctx, directory+"/"+contractFile, 0, 0, 0444, data); err != nil {
		return ErrLaunch
	}
	return nil
}

func (v *LaunchVolumes) read(ctx context.Context, native *incusapi.Writer, launch journal.Launch) (initwrap.Contract, error) {
	var contract initwrap.Contract
	path := "/" + contractDirectory(launch) + "/" + contractFile
	data, err := v.target(native).ReadCustomVolumeFile(ctx, v.cfg.Pool, v.cfg.Contracts, path, initwrap.MaxContractBytes)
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
	init := v.init
	if init == nil {
		return "", nil
	}
	v.publishMu.Lock()
	defer v.publishMu.Unlock()
	volume, err := v.target(native).RetainedBootstrapVolume(ctx, v.cfg.Pool, v.cfg.Wrapper, init.Owner)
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

// StageMemberInit publishes the member's verified init executable on its
// wrapper volume and returns its digest. The member's broker records the
// digest, so a restarted reconciler finds the same bytes again with
// RecoverMemberInit after the broker has started.
func (v *LaunchVolumes) StageMemberInit(ctx context.Context) (journal.Digest, error) {
	if v.member == nil || v.init == nil {
		return "", ErrLaunch
	}
	return v.provisionWrapper(ctx, nil)
}

// RecoverMemberInit reads back the init executable that StageMemberInit
// published on member under digest, from the wrapper volume owned by owner,
// and returns it as that member's payload. Only the file API writes the
// root-owned volume, and the bytes must match digest.
func RecoverMemberInit(ctx context.Context, cfg LaunchConfig, member *incusapi.Writer, owner uuid.UUID, digest journal.Digest) (*InitPayload, error) {
	if !cfg.validVolumes() || member == nil || owner == uuid.Nil || !policy.ValidDigest(string(digest)) {
		return nil, initartifact.ErrArtifact
	}
	volume, err := member.RetainedBootstrapVolume(ctx, cfg.Pool, cfg.Wrapper, owner)
	if err != nil {
		return nil, errors.Join(initartifact.ErrArtifact, err)
	}
	data, err := volume.Read(ctx, "/"+wrapperDirectory(digest)+"/"+initFilename, 0, 0, 0755, initartifact.MaxBytes)
	if err != nil || journal.Hash(data) != digest {
		return nil, initartifact.ErrArtifact
	}
	return &InitPayload{Owner: owner, Binary: data}, nil
}

func (v *LaunchVolumes) verifyWrapper(ctx context.Context, native *incusapi.Writer, launch journal.Launch) error {
	if err := v.refuseLegacy(launch); err != nil {
		return err
	}
	if launch.Wrapper == "" {
		return nil
	}
	if v.init == nil {
		return initartifact.ErrArtifact
	}
	volume, err := v.target(native).RetainedBootstrapVolume(ctx, v.cfg.Pool, v.cfg.Wrapper, v.init.Owner)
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
	native = v.target(native)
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

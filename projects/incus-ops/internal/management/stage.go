package management

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/managementplan"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const WorkerFlag = "-management-upgrade-worker"

type Coordinator struct {
	Writer    native
	Dir       string
	Owner     uuid.UUID
	Bootstrap string
	Identity  string
	// CheckClusterConfig proves that the runtime accepts a -cluster-config
	// file. A handoff to cluster mode requires it.
	CheckClusterConfig func([]byte) error
}

// Schedule consumes a candidate that has already passed the source's Git
// history check and the engine's graph validation.
func (c Coordinator) Schedule(ctx context.Context, previousCommit, commit string, previous, desired manifest.Set) error {
	// A handoff never renames or removes a role. Name the change instead of
	// the generic transition error.
	if err := managementplan.NameChangeError(roleNames(previous).Changes(roleNames(desired))); err != nil {
		return fmt.Errorf("%w: %w", errUpgrade, err)
	}
	transition, err := desired.ManagementTransition(previous)
	if err != nil {
		return err
	}
	image := transition.Image
	// The active identity may still use the previous scheme.
	if _, ok := previous.MatchManagementIdentity(c.Identity); !ok {
		return fmt.Errorf("%w: active identity does not match coordinator", errUpgrade)
	}
	from := c.Identity
	next, err := StagePlan(desired)
	if err != nil {
		return err
	}
	to := next.To
	root, err := os.OpenRoot(c.Dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	p, err := ReadPlan(root)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case p.Owner != c.Owner:
		return fmt.Errorf("%w: prior plan is incompatible", errUpgrade)
	case p.Phase == complete && p.To == from:
	case p.Phase == aborted && p.From == from && p.Commit == commit && p.To == to && !strings.HasPrefix(p.Reason, supersededReason):
		// The target release already refused this exact plan.
		return fmt.Errorf("%w: the handoff to revision %s was aborted: %s", errUpgrade, commit, p.Reason)
	case (p.Phase == staged || p.Phase == aborted) && p.From == from:
		if err := c.supersede(ctx, root, commit); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: prior plan is incompatible", errUpgrade)
	}
	layout := desired.IncusOps.Spec
	p = next
	p.Owner, p.Bootstrap, p.From, p.PreviousCommit, p.Commit = c.Owner, c.Bootstrap, from, previousCommit, commit
	p.Architecture, p.Reconciler, p.Broker, p.Phase = image.Architecture, layout.ReconcilerRef.Name, layout.BrokerRef.Name, staged
	reconciler, _, err := c.Writer.GetInstance(ctx, p.Reconciler)
	if err != nil {
		return err
	}
	if reconciler == nil {
		return fmt.Errorf("%w: reconciler instance missing", errUpgrade)
	}
	p.FromImage = reconciler.Config["volatile.base_image"]
	if !policy.ValidDigest(p.FromImage) {
		return fmt.Errorf("%w: reconciler base image is not a digest", errUpgrade)
	}
	for name, to := range transition.To {
		if from := transition.From[name]; !from.Equal(to) {
			if p.Settings == nil {
				p.Settings = make(map[string]SettingsChange)
			}
			p.Settings[name] = SettingsChange{From: from, To: to}
		}
	}
	p.Cluster = transition.Cluster
	if err := c.checkNetworks(ctx, p); err != nil {
		return err
	}
	if !validBootstrapMarker(root, p, p.From) {
		return fmt.Errorf("%w: bootstrap handoff marker mismatch", errUpgrade)
	}
	if err := c.Writer.CheckVolumeProject(ctx); err != nil {
		return fmt.Errorf("%w: volume project check: %v", errUpgrade, err)
	}
	p.ToImage = p.FromImage
	if transition.ImageChanged {
		source := image.Source.OCI.NativePublicSource()
		p.ToImage, err = c.Writer.ImportOCIImage(ctx, api.InstanceSource{
			Type: source.Type, Server: source.Server, Protocol: source.Protocol, Alias: source.Alias,
		}, p.Architecture, true)
		if err != nil {
			return fmt.Errorf("import management upgrade image: %w", err)
		}
	}
	process, err := c.Writer.OCIImageProcess(ctx, p.ToImage)
	if err != nil {
		return fmt.Errorf("%w: inspect upgrade image process: %v", errUpgrade, err)
	}
	if process.User.UID == 0 || process.User.GID == 0 {
		return fmt.Errorf("%w: upgrade image runs as root", errUpgrade)
	}
	defaults := process.Defaults()
	hashes := []*string{&p.ReconcilerSpec, &p.BrokerSpec}
	for i, r := range p.roles() {
		live, _, err := readRole(ctx, c.Writer, p, r)
		if err != nil {
			return fmt.Errorf("%w: read role %s: %v", errUpgrade, r.name, err)
		}
		if live.StatusCode != api.Running {
			return fmt.Errorf("%w: role %s is not running", errUpgrade, r.name)
		}
		if live.Config["volatile.base_image"] != p.FromImage {
			return fmt.Errorf("%w: role %s base image drifted", errUpgrade, r.name)
		}
		if live.Config["oci.uid"] != defaults["oci.uid"] || live.Config["oci.gid"] != defaults["oci.gid"] ||
			live.Config["oci.cwd"] != defaults["oci.cwd"] {
			return fmt.Errorf("%w: role %s OCI process defaults drifted", errUpgrade, r.name)
		}
		if err := verifyVolumes(ctx, c.Writer, p, live); err != nil {
			return fmt.Errorf("%w: role %s volumes: %v", errUpgrade, r.name, err)
		}
		if err := c.Writer.CheckRebuild(ctx, r.name); err != nil {
			return fmt.Errorf("%w: role %s rebuild precondition: %v", errUpgrade, r.name, err)
		}
		*hashes[i], err = roleHash(live, p, r.mode)
		if err != nil {
			return err
		}
	}
	if change, ok := p.Settings[p.Reconciler]; ok && change.To.MetricsConsumer != "" && change.To.MetricsConsumer != change.From.MetricsConsumer {
		// A new metrics consumer needs its volume before the roles stop, as
		// bootstrap creates it before the reconciler starts.
		if err := desired.ValidateMetricsConsumer(change.To.MetricsConsumer); err != nil {
			return fmt.Errorf("metrics consumer: %w", err)
		}
		if err := ensureMetricsVolume(ctx, c.Writer, p, reconciler, change.To.MetricsConsumer); err != nil {
			return err
		}
	}
	if err := c.checkCluster(ctx, p); err != nil {
		return err
	}
	// Check the helper's exact config before scheduling a durable transition.
	if _, err := workerPayload(reconciler, p); err != nil {
		return err
	}
	if err := writePlan(root, p); err != nil {
		return err
	}
	return c.ensureWorker(ctx, p)
}

// ensureMetricsVolume provisions the metrics volume of consumer as bootstrap
// does: a shifted filesystem volume owned by the deployment, whose root belongs
// to the reconciler's user and group. An existing volume keeps the identity
// that created it. Its contents are never touched.
func ensureMetricsVolume(ctx context.Context, w native, p Plan, reconciler *api.Instance, consumer string) error {
	pool, err := rootPool(reconciler.Devices)
	if err != nil {
		return err
	}
	uid, gid, err := roleOwner(reconciler)
	if err != nil {
		return err
	}
	name := manifest.IncusMetricsVolume(consumer)
	identity := p.To
	volume, _, err := w.GetCustomVolume(ctx, pool, name)
	switch {
	case err == nil && volume != nil:
		// An existing volume keeps its identity and root. Its root cannot be
		// changed while it is attached, which a re-added consumer's volume is.
		return nil
	case !api.StatusErrorCheck(err, http.StatusNotFound):
		return fmt.Errorf("%w: metrics volume %s: %v", errUpgrade, name, err)
	}
	if err := w.EnsureBootstrapVolumeRoot(ctx, pool, name, p.Owner, identity, uid, gid, metricsRootMode); err != nil {
		return fmt.Errorf("%w: metrics volume %s: %v", errUpgrade, name, err)
	}
	return nil
}

// metricsRootMode is the mode of the metrics volume root, as bootstrap sets it.
const metricsRootMode = 0o755

// roleOwner is the non-root user and group of the reconciler's image.
func roleOwner(live *api.Instance) (uint32, uint32, error) {
	uid, uidErr := strconv.ParseUint(live.Config["oci.uid"], 10, 32)
	gid, gidErr := strconv.ParseUint(live.Config["oci.gid"], 10, 32)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 {
		return 0, 0, errUpgrade
	}
	return uint32(uid), uint32(gid), nil
}

// roleNames are the declared management role names of a set.
func roleNames(set manifest.Set) managementplan.Names {
	if set.IncusOps == nil {
		return managementplan.Names{}
	}
	return managementplan.Names{Reconciler: set.IncusOps.Spec.ReconcilerRef.Name, Broker: set.IncusOps.Spec.BrokerRef.Name}
}

// supersededReason prefixes the reason of a plan that a newer revision
// replaced before it fenced.
const supersededReason = "superseded by revision "

// StagePlan computes the part of a plan that the target release must
// reproduce: the desired snapshot and its identity under the current scheme.
// A set without authored input uses the previous scheme. The cross-release
// test stages fixtures through this function of the previous release.
func StagePlan(desired manifest.Set) (Plan, error) {
	snapshot, err := manifest.EncodeSnapshot(desired)
	if err != nil {
		return Plan{}, err
	}
	p := Plan{Snapshot: snapshot, IdentityScheme: manifest.ManagementIdentityScheme}
	if p.To, err = desired.ManagementIdentity(); err != nil {
		p.IdentityScheme = 0
		p.To, err = desired.ManagementIdentityOf(manifest.PreviousManagementIdentityScheme)
	}
	return p, err
}

// HandoffState is the old reconciler's view of the handoff checkpoint.
type HandoffState struct {
	// Pending stops Git admission until the handoff completes.
	Pending bool
	// Staged names the revision of a plan that has not fenced. A newer
	// revision may supersede it; fenced and later phases are binding.
	Staged string
}

// Maintain resumes a staged handoff or retires a completed or aborted helper.
// An old controller must never accept another Git snapshot after a cutover
// has fenced it.
func (c Coordinator) Maintain(ctx context.Context) (HandoffState, error) {
	root, err := os.OpenRoot(c.Dir)
	if err != nil {
		return HandoffState{}, err
	}
	defer func() { _ = root.Close() }()
	p, err := ReadPlan(root)
	if errors.Is(err, os.ErrNotExist) {
		return HandoffState{}, nil
	}
	if err != nil || p.Owner != c.Owner || p.Bootstrap != c.Bootstrap {
		return HandoffState{}, errUpgrade
	}
	switch {
	case p.From == c.Identity && p.Phase == staged:
		return HandoffState{Pending: true, Staged: p.Commit}, c.ensureWorker(ctx, p)
	case p.From == c.Identity && p.Phase == aborted:
		// Nothing was fenced. Remove the idle helper and keep reconciling.
		return HandoffState{}, c.removeWorker(ctx, p)
	case p.From == c.Identity:
		return HandoffState{Pending: true}, nil
	case p.To == c.Identity && p.Phase == released:
		return HandoffState{Pending: true}, nil
	case p.To == c.Identity && p.Phase == complete:
		return HandoffState{}, c.removeWorker(ctx, p)
	default:
		return HandoffState{}, errUpgrade
	}
}

// Supersede aborts a plan that has not fenced, so that a newer revision can
// be admitted. It fails if the plan is binding.
func (c Coordinator) Supersede(ctx context.Context, commit string) error {
	root, err := os.OpenRoot(c.Dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return c.supersede(ctx, root, commit)
}

func (c Coordinator) supersede(ctx context.Context, root *os.Root, commit string) error {
	lock, err := policy.LockFile(root, transitionLock)
	if err != nil {
		return fmt.Errorf("%w: the handoff helper holds the transition lock", errUpgrade)
	}
	p, err := ReadPlan(root)
	if errors.Is(err, os.ErrNotExist) {
		_ = lock.Close()
		return nil
	}
	switch {
	case err != nil || p.Owner != c.Owner || p.Bootstrap != c.Bootstrap || p.From != c.Identity:
		err = errUpgrade
	case p.Phase == staged:
		p.Phase, p.Reason = aborted, supersededReason+commit
		err = writePlan(root, p)
	case p.Phase != aborted:
		err = fmt.Errorf("%w: the staged plan has fenced and is binding", errUpgrade)
	}
	_ = lock.Close()
	if err != nil {
		return err
	}
	// The helper re-reads the plan under the lease before it fences, so it
	// stays idle once the plan is aborted.
	return c.removeWorker(ctx, p)
}

func (c Coordinator) ensureWorker(ctx context.Context, p Plan) error {
	reconciler, _, err := readRole(ctx, c.Writer, p, p.roles()[0])
	if err != nil {
		return err
	}
	req, err := workerPayload(reconciler, p)
	if err != nil {
		return err
	}
	live, err := c.readWorker(ctx, p)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		id, createErr := c.Writer.CreateInstance(ctx, req)
		if err := wait(ctx, c.Writer, id, createErr); err != nil {
			return err
		}
		live, err = c.readWorker(ctx, p)
	}
	if err != nil {
		return err
	}
	if !maps.EqualFunc(live.Devices, req.Devices, maps.Equal[map[string]string]) {
		return errUpgrade
	}
	for key, value := range req.Config {
		if live.Config[key] != value {
			return errUpgrade
		}
	}
	if live.StatusCode == api.Stopped {
		if err := mountTargets(ctx, c.Writer, live); err != nil {
			return err
		}
	}
	return power(ctx, c.Writer, live, api.Running, "start")
}

func (c Coordinator) readWorker(ctx context.Context, p Plan) (*api.Instance, error) {
	live, _, err := c.Writer.GetInstance(ctx, workerName)
	if err != nil {
		return nil, err
	}
	if live == nil || live.Name != workerName || live.Architecture != p.Architecture ||
		live.Type != string(api.InstanceTypeContainer) || live.Ephemeral || live.Stateful || len(live.Profiles) != 0 ||
		live.Config[incusapi.BootstrapOwnerKey] != p.Owner.String() || live.Config[workerKey] != p.Commit ||
		live.Config["volatile.base_image"] != p.ToImage {
		return nil, errUpgrade
	}
	return live, nil
}

func (c Coordinator) removeWorker(ctx context.Context, p Plan) error {
	live, err := c.readWorker(ctx, p)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := power(ctx, c.Writer, live, api.Stopped, "stop"); err != nil {
		return err
	}
	id, err := c.Writer.RemoveManagementWorker(ctx, workerName, p.Owner, p.Commit)
	return wait(ctx, c.Writer, id, err)
}

func workerPayload(live *api.Instance, p Plan) (api.InstancesPost, error) {
	argv, err := roleArgs(live, "reconcile")
	if err != nil || slices.Contains(argv, WorkerFlag) {
		return api.InstancesPost{}, errUpgrade
	}
	// The worker gets only the identities used to fence the handoff: no journal,
	// broker state or workload volume, and no writable mount. Its credentials
	// volume is the reconciler's ops-credentials volume, mounted read-only as a
	// whole, so it can read the provider tokens too (ADR-044).
	if slices.Contains(argv, "-policy-dir") || slices.Contains(argv, "-ack-dir") {
		return api.InstancesPost{}, errUpgrade
	}
	required := []string{"/ops-handoff", "/ops-inputs"}
	credentialFlags := []string{"-client-cert", "-client-key", "-server-cert"}
	var controlKeyDir string
	if slices.Contains(argv, "-control-url") || slices.Contains(argv, "-control-broker") {
		if idx := slices.Index(argv, "-control-self-signed-key"); idx >= 3 {
			if idx+1 >= len(argv) || !path.IsAbs(argv[idx+1]) {
				return api.InstancesPost{}, errUpgrade
			}
			controlKeyDir = path.Dir(argv[idx+1])
			if path.Base(controlKeyDir) != brokercontrol.ReconcilerKeyDirectory {
				return api.InstancesPost{}, errUpgrade
			}
		} else {
			credentialFlags = append(credentialFlags, "-control-tls-cert", "-control-tls-key", "-control-server-ca")
		}
	} else {
		idx := slices.Index(argv, "-control-dir")
		if idx < 3 || idx+1 >= len(argv) || argv[idx+1] != "/ops-broker-control" {
			return api.InstancesPost{}, errUpgrade
		}
		required = append(required, "/ops-broker-control")
	}
	for _, flag := range credentialFlags {
		idx := slices.Index(argv, flag)
		if idx < 3 || idx+1 >= len(argv) || !path.IsAbs(argv[idx+1]) {
			return api.InstancesPost{}, errUpgrade
		}
		required = append(required, path.Clean(argv[idx+1]))
	}
	devices := make(api.DevicesMap)
	var roots, nics, keyMounts int
	for name, d := range live.Devices {
		switch {
		case d["type"] == "nic" && d["network"] != "":
			nics++
			devices[name] = map[string]string{"type": "nic", "network": d["network"], "name": d["name"]}
		case d["type"] == "disk" && d["path"] == "/" && d["pool"] != "" && d["source"] == "":
			roots++
			devices[name] = map[string]string{"type": "disk", "path": "/", "pool": d["pool"]}
		case d["type"] == "disk" && d["pool"] != "" && strings.HasPrefix(d["path"], "/ops-"):
			target := d["path"]
			if controlKeyDir != "" && target == path.Dir(controlKeyDir) && d["source"] != "" {
				// Mount only the control key directory. The remaining
				// certificate store contains ACME and workload keys.
				keyDevice := maps.Clone(d)
				keyDevice["source"] = path.Join(d["source"], brokercontrol.ReconcilerKeyDirectory)
				keyDevice["path"] = controlKeyDir
				keyDevice["readonly"] = "true"
				devices[name] = keyDevice
				keyMounts++
				continue
			}
			n := len(required)
			required = slices.DeleteFunc(required, func(file string) bool { return file == target || strings.HasPrefix(file, target+"/") })
			if len(required) < n {
				devices[name] = maps.Clone(d)
				if target != "/ops-handoff" {
					devices[name]["readonly"] = "true"
				}
			}
		}
	}
	if roots != 1 || nics != 1 || len(required) != 0 || (controlKeyDir != "" && keyMounts != 1) {
		return api.InstancesPost{}, errUpgrade
	}
	return api.InstancesPost{Name: workerName, Type: api.InstanceTypeContainer,
		Source: api.InstanceSource{Type: "image", Fingerprint: p.ToImage},
		InstancePut: api.InstancePut{Architecture: p.Architecture, Devices: devices, Profiles: []string{},
			Config: api.ConfigMap{"oci.entrypoint": shellquote.Join(append(argv, WorkerFlag)...),
				"oci.uid": live.Config["oci.uid"], "oci.gid": live.Config["oci.gid"], "security.idmap.isolated": "true",
				"boot.autostart": "true", "boot.autorestart": "true",
				incusapi.BootstrapOwnerKey: p.Owner.String(), workerKey: p.Commit}},
	}, nil
}

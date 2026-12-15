package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/managementplan"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

type native interface {
	GetInstance(context.Context, string) (*api.Instance, string, error)
	GetCustomVolume(context.Context, string, string) (*api.StorageVolume, string, error)
	PublishCredentials(context.Context, string, uuid.UUID, string, uint32, uint32, []incusapi.CredentialFile) error
	ReadRetainedBootstrapFile(context.Context, string, string, uuid.UUID, string, int) ([]byte, error)
	CheckVolumeProject(context.Context) error
	CheckRebuild(context.Context, string) error
	NetworkUsable(context.Context, string) bool
	OCIImageProcess(context.Context, string) (incusapi.OCIProcess, error)
	ImportOCIImage(context.Context, api.InstanceSource, string, bool) (string, error)
	LocalOCIImage(context.Context, string, string, bool) error
	CreateInstance(context.Context, api.InstancesPost) (uuid.UUID, error)
	RemoveManagementWorker(context.Context, string, uuid.UUID, string) (uuid.UUID, error)
	ChangePower(context.Context, string, string) (uuid.UUID, error)
	RebuildInstance(context.Context, string, string, string) (uuid.UUID, error)
	UpdateInstance(context.Context, string, string, api.InstancePut) (uuid.UUID, error)
	WaitOperation(context.Context, uuid.UUID) (*api.Operation, error)
	EnsureBootstrapGuestMount(context.Context, string, string) error
	GetPool(context.Context, string) (*api.StoragePool, string, error)
	EnsureMemberEnrollment(context.Context, string, uuid.UUID, bool) (uuid.UUID, error)
	CheckMemberStartup(context.Context, string, []string) error
	EnsureBootstrapVolumeRoot(context.Context, string, string, uuid.UUID, string, uint32, uint32, int) error
}

// roleNIC is the network device that bootstrap attaches to a role with a
// Network reference.
const roleNIC = "eth0"

type role struct {
	name string
	hash string
	mode string
}

func (p Plan) roles() [2]role {
	return [2]role{{p.Reconciler, p.ReconcilerSpec, "reconcile"}, {p.Broker, p.BrokerSpec, "broker"}}
}

func readRole(ctx context.Context, w native, p Plan, r role) (*api.Instance, string, error) {
	live, tag, err := w.GetInstance(ctx, r.name)
	if err != nil {
		return nil, "", err
	}
	if live == nil || live.Name != r.name || live.Ephemeral || live.Stateful ||
		live.Type != string(api.InstanceTypeContainer) || live.Architecture != p.Architecture ||
		live.Config["image.type"] != "oci" || len(live.Profiles) != 0 ||
		live.Config[incusapi.BootstrapOwnerKey] != p.Owner.String() {
		return nil, "", errUpgrade
	}
	id := live.Config[incusapi.BootstrapIdentityKey]
	image := live.Config["volatile.base_image"]
	if (id != p.From || image != p.FromImage) && (image != p.ToImage || (id != p.From && id != p.To)) {
		return nil, "", errUpgrade
	}
	hash, err := roleHash(live, p, r.mode)
	if err != nil || (r.hash != "" && hash != r.hash) {
		return nil, "", errUpgrade
	}
	return live, tag, nil
}

func roleHash(live *api.Instance, p Plan, mode string) (string, error) {
	config := maps.Clone(live.Config)
	for key := range config {
		if strings.HasPrefix(key, "volatile.") || strings.HasPrefix(key, "image.") {
			delete(config, key)
		}
	}
	argv, err := roleArgs(live, mode)
	if err != nil {
		return "", err
	}
	argv, devices, err := switchBrokerControl(argv, live.Devices, p, mode, true)
	if err != nil {
		return "", err
	}
	if mode == "reconcile" {
		if argv, err = replaceArg(argv, "-management-identity", config[incusapi.BootstrapIdentityKey], p.From); err != nil {
			return "", err
		}
		// Hash the reconciler as it was before a cluster switch.
		cluster, err := desiredCluster(p)
		if err != nil {
			return "", err
		}
		argv = beforeClusterSwitch(argv, cluster)
	}
	// Hash the role as it was before the credential migration and the
	// cutover, so the staged hash still identifies it once the worker has
	// moved the credentials.
	set, err := snapshotSet(p)
	if err != nil {
		return "", err
	}
	if argv, devices, err = restoreLegacyCredentials(mode, argv, devices, set); err != nil {
		return "", err
	}
	volumes, err := credentialVolumes(p)
	if err != nil {
		return "", err
	}
	argv, devices = beforeCredentialMove(mode, argv, devices, volumes)
	config[incusapi.BootstrapIdentityKey] = p.From
	if change, ok := p.Settings[live.Name]; ok {
		// Hash the role with its previous settings, so the staged hash still
		// identifies the role after the worker has applied the new settings.
		devices, argv, err = applySettings(config, devices, argv, change.From, change.To)
		if err != nil {
			return "", err
		}
	}
	config["oci.entrypoint"] = shellquote.Join(argv...)
	data, err := json.Marshal(struct {
		Config  api.ConfigMap
		Devices api.DevicesMap
	}{config, devices})
	return digest(data), err
}

// applySettings sets the handoff configuration keys, the network of the role
// NIC and the metrics consumer to target. other names the opposite settings,
// whose keys are removed when target omits them. It returns a copy of the
// devices and the entrypoint arguments.
func applySettings(config api.ConfigMap, devices api.DevicesMap, argv []string, target, other manifest.RoleSettings) (api.DevicesMap, []string, error) {
	for key := range other.Config {
		if _, ok := target.Config[key]; !ok {
			delete(config, key)
		}
	}
	for key, value := range target.Config {
		config[key] = value
	}
	result := make(api.DevicesMap, len(devices))
	for name, device := range devices {
		result[name] = maps.Clone(device)
	}
	if target.Network != "" {
		nic, ok := result[roleNIC]
		if !ok || nic["type"] != "nic" || nic["network"] == "" {
			return nil, nil, errUpgrade
		}
		nic["network"] = target.Network
	}
	if target.MetricsConsumer != other.MetricsConsumer {
		var err error
		if result, err = withMetrics(result, target.MetricsConsumer); err != nil {
			return nil, nil, err
		}
		argv = managementplan.SetMetricsFlag(argv, target.MetricsConsumer != "")
	}
	return result, argv, nil
}

// withMetrics returns a copy of the devices with the metrics mount of the
// consumer, which bootstrap gives the reconciler: a writable disk device,
// named after its volume, on the root pool. Any other device on the mount is
// removed. An empty consumer leaves no device on the mount. Its volume is
// never removed here.
func withMetrics(devices api.DevicesMap, consumer string) (api.DevicesMap, error) {
	result := make(api.DevicesMap, len(devices)+1)
	for name, device := range devices {
		if device["path"] != manifest.IncusMetricsMount {
			result[name] = maps.Clone(device)
		}
	}
	if consumer == "" {
		return result, nil
	}
	pool, err := rootPool(devices)
	if err != nil {
		return nil, err
	}
	volume := manifest.IncusMetricsVolume(consumer)
	result[volume] = map[string]string{"type": "disk", "pool": pool, "source": volume,
		"path": manifest.IncusMetricsMount, "readonly": "false"}
	return result, nil
}

// rootPool is the storage pool of the role's root disk.
func rootPool(devices api.DevicesMap) (string, error) {
	for _, device := range devices {
		if device["type"] == "disk" && device["path"] == "/" && device["pool"] != "" {
			return device["pool"], nil
		}
	}
	return "", errUpgrade
}

func roleArgs(live *api.Instance, mode string) ([]string, error) {
	argv, err := managementplan.Args(live, mode)
	if err != nil {
		return nil, errUpgrade
	}
	return argv, nil
}

func replaceArg(argv []string, name, from, to string) ([]string, error) {
	argv, ok := managementplan.ReplaceFlag(argv, name, from, to)
	if !ok {
		return nil, errUpgrade
	}
	return argv, nil
}

func wait(ctx context.Context, w native, id uuid.UUID, err error) error {
	if err != nil {
		return err
	}
	op, err := w.WaitOperation(ctx, id)
	if err != nil {
		return err
	}
	if op == nil || op.StatusCode != api.Success {
		return errors.New("native management operation did not succeed")
	}
	return nil
}

func power(ctx context.Context, w native, live *api.Instance, desired api.StatusCode, op string) error {
	if live.StatusCode == desired {
		return nil
	}
	if live.StatusCode != api.Running && live.StatusCode != api.Stopped {
		return errUpgrade
	}
	id, err := w.ChangePower(ctx, live.Name, op)
	return wait(ctx, w, id, err)
}

func verifyVolumes(ctx context.Context, w native, p Plan, live *api.Instance) error {
	for name, d := range live.Devices {
		bootstrapVolume := strings.HasPrefix(d["source"], "ops-")
		legacyMetrics := !bootstrapVolume && live.Name == p.Reconciler &&
			d["source"] != "" && d["path"] == manifest.IncusMetricsMount
		switch {
		case d["type"] == "nic" && d["network"] != "":
		case d["type"] == "disk" && d["pool"] != "" && d["source"] == "" && d["path"] == "/":
		case d["type"] == "disk" && d["pool"] != "" && strings.HasPrefix(d["path"], "/ops-") &&
			(bootstrapVolume || legacyMetrics):
			volume, _, err := w.GetCustomVolume(ctx, d["pool"], d["source"])
			if err != nil {
				return fmt.Errorf("device %s volume %s: %w", name, d["source"], err)
			}
			if volume == nil || volume.Name != d["source"] || volume.Type != "custom" ||
				volume.ContentType != "filesystem" || volume.Config["security.shifted"] != "true" {
				return fmt.Errorf("%w: device %s volume %s is not a shifted filesystem", errUpgrade, name, d["source"])
			}
			if legacyMetrics {
				argv, argsErr := roleArgs(live, "reconcile")
				marker, err := journal.ReadMarker(volume.Config)
				if argsErr != nil {
					return fmt.Errorf("%w: device %s role args: %v", errUpgrade, name, argsErr)
				}
				if !slices.Contains(argv, "-incus-metrics") {
					return fmt.Errorf("%w: device %s missing -incus-metrics", errUpgrade, name)
				}
				if err != nil {
					return fmt.Errorf("%w: device %s journal marker: %v", errUpgrade, name, err)
				}
				if marker.Controller != p.Owner {
					return fmt.Errorf("%w: device %s journal marker owner mismatch", errUpgrade, name)
				}
			} else if volume.Config[incusapi.BootstrapOwnerKey] != p.Owner.String() {
				return fmt.Errorf("%w: device %s bootstrap owner mismatch", errUpgrade, name)
			}
		default:
			return fmt.Errorf("%w: unsupported device %s", errUpgrade, name)
		}
	}
	return nil
}

func mountTargets(ctx context.Context, w native, live *api.Instance) error {
	for _, d := range live.Devices {
		target := d["path"]
		if strings.HasPrefix(target, "/ops-") {
			base, _, _ := strings.Cut(target[1:], "/")
			if err := w.EnsureBootstrapGuestMount(ctx, live.Name, "/"+base); err != nil {
				return err
			}
			if target != "/"+base {
				if err := w.EnsureBootstrapGuestMount(ctx, live.Name, target); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

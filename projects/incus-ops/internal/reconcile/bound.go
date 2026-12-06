package reconcile

import (
	"context"
	"maps"
	"slices"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"

	"github.com/sphr2k/incus-ops/internal/initwrap"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// BoundRefresh supplies broker-side startup authorization and a one-time
// restart decision. Native writes still run through the journal and guard.
type BoundRefresh struct {
	BeforeStart    func(context.Context) error
	ConsumeRestart func(context.Context) (bool, error)
}

func (refresh *BoundRefresh) restartAllowed(spec manifest.InstanceSpec, running, allowPower bool) bool {
	return refresh != nil && refresh.ConsumeRestart != nil && running && allowPower &&
		spec.PowerState == "Running" && spec.AllowRestart != nil && *spec.AllowRestart &&
		spec.SecretRefresh != nil && spec.SecretRefresh.RestartOnChange
}

// BoundInstance applies the rendered OCI configuration after broker ACK. Its
// applier guard is specific to the ready binding and runs again at submission.
func (a *Applier) BoundInstance(ctx context.Context, desired manifest.Instance, rev journal.Revision, volumes *LaunchVolumes,
	grant policy.Binding, publication policy.Revision, refresh *BoundRefresh,
) error {
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: desired.Metadata.Project, Name: desired.Metadata.Name}
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if err != nil {
		return err
	}
	if !OwnedOCIInstance(live.instance) || live.marker.Resource != grant.ResourceID ||
		grant.Project != key.Project || grant.Instance != key.Name || entry.Applied == nil || entry.Applied.Retained {
		return journal.ErrOwnership
	}
	if entry.Launch == nil && !HeldOCIInstance(live.instance) {
		return ErrLaunch
	}
	if err := checkNetworkChange(live.instance, desired.Spec, appliedFields(entry)); err != nil {
		return err
	}
	if err := volumes.validateNative(ctx, a.native); err != nil {
		return err
	}
	if desired.Spec.Incus.Source != nil {
		source, err := digest(desired.Spec.Incus.Source)
		if err != nil {
			return err
		}
		if source != entry.Applied.RootSource {
			entry, live, err = a.rebuild(ctx, desired, key, rev, entry, live, source, true)
			if err != nil {
				return err
			}
		}
	}
	if !a.canReserveEntrypoint(ctx, live.instance, entry) || !safeLaunchFields(desired.Spec.Incus, live.instance, entry, volumes) {
		return ErrLaunch
	}
	launch, err := a.provisionLaunch(ctx, desired.Spec.Incus, key, rev, volumes, entry, live.instance, grant, publication)
	if err != nil {
		return err
	}

	devices, err := launchDevices(volumes, launch, live.instance, len(grant.Files) > 0)
	if err != nil {
		return err
	}
	if err := a.checkFileTargets(ctx, live.instance, desired.Spec.Incus, appliedFields(entry)); err != nil {
		return err
	}
	if !sameRootPool(*live.instance, desired.Spec.Incus) {
		return ErrUnsupported
	}
	command := launchCommand(launch)
	filesChanged := fileDevicesChanged(live.instance, desired.Spec.Incus, appliedFields(entry))
	isRunning := live.instance.StatusCode == api.Running
	wasRunning := isRunning
	if isRunning && (!matchesLaunch(live.instance, devices, command) || filesChanged) {
		if desired.Spec.PowerState == "Unmanaged" || !a.options.AllowPower || (desired.Spec.PowerState != "Stopped" &&
			(desired.Spec.AllowRestart == nil || !*desired.Spec.AllowRestart)) {
			if filesChanged {
				return ErrFileUpdatePending
			}
			return ErrUnsupported
		}
		if err := a.power(ctx, key, rev, "Stopped", nil); err != nil {
			return err
		}
		isRunning = false
	}
	if refresh.restartAllowed(desired.Spec, isRunning, a.options.AllowPower) {
		if err := a.authorize(ctx, key, rev); err != nil {
			return err
		}
		restart, err := refresh.ConsumeRestart(ctx)
		if err != nil {
			return err
		}
		if restart {
			if err := a.power(ctx, key, rev, "Stopped", func(current resourceState) bool {
				return OwnedOCIInstance(current.instance) && matchesLaunch(current.instance, devices, command)
			}); err != nil {
				return err
			}
			isRunning = false
		}
	}
	if !isRunning {
		for _, target := range []string{wrapperTarget, contractTarget, socketTarget} {
			if err := a.authorize(ctx, key, rev); err != nil {
				return err
			}
			if err := a.native.EnsureGuestDirectory(ctx, key.Name, target); err != nil {
				return ErrLaunchMount
			}
		}
	}

	rendered := renderLaunch(desired, devices, command)
	if err := a.instance(ctx, rendered, rev, true); err != nil {
		return err
	}
	if desired.Spec.PowerState == "Unmanaged" {
		return nil
	}
	if !a.options.AllowPower {
		return ErrUnsupported
	}
	if desired.Spec.PowerState == "Stopped" {
		return a.powerWithPolicy(ctx, key, rev, "Stopped", nil, nil, desired.Spec.RestartOnCrash)
	}
	if _, err := volumes.read(ctx, a.native, launch); err != nil {
		return ErrLaunchFile
	}
	if err := volumes.verifyWrapper(ctx, a.native, launch); err != nil {
		return err
	}
	var beforeStart func(context.Context) error
	if refresh != nil {
		beforeStart = refresh.BeforeStart
	}
	restart := desired.Spec.RestartOnCrash
	if wasRunning && !isRunning {
		// This is an explicitly allowed configuration restart, not a crash.
		restart = nil
	}
	return a.powerWithPolicy(ctx, key, rev, "Running", func(current resourceState) bool {
		return OwnedOCIInstance(current.instance) && matchesLaunch(current.instance, devices, command) &&
			!util.IsTrue(current.instance.ExpandedConfig["boot.autorestart"])
	}, beforeStart, restart)
}

func OwnedOCIInstance(live *api.Instance) bool {
	return live != nil && !live.Ephemeral && (live.StatusCode == api.Stopped || live.StatusCode == api.Running) &&
		live.Type == string(api.InstanceTypeContainer) &&
		(live.Config["image.type"] == "oci" || util.IsTrue(live.ExpandedConfig["volatile.container.oci"]))
}

// A local value written by Incus itself on OCI import can be replaced by the
// wrapper. A different, unmanaged local entrypoint remains protected.
func (a *Applier) canReserveEntrypoint(ctx context.Context, live *api.Instance, entry journal.Entry) bool {
	current := live.Config["oci.entrypoint"]
	if current == "" || slices.Contains(entry.Applied.OwnedFields, ownership.Field{Kind: ownership.Config, Name: "oci.entrypoint"}) {
		return true
	}
	process, err := a.native.OCIImageProcess(ctx, live.Config["volatile.base_image"])
	return err == nil && process.Defaults()["oci.entrypoint"] == current
}

func safeLaunchFields(spec manifest.InstanceFields, live *api.Instance, entry journal.Entry, volumes *LaunchVolumes) bool {
	owned := entry.Applied.OwnedFields
	reserved := volumes.devices(journal.Launch{})
	if spec.Devices != nil {
		for name, device := range *spec.Devices {
			if reserved[name] != nil || name == secretFilesDevice || launchPathConflict(device["path"]) {
				return false
			}
		}
	}
	for name, device := range live.ExpandedDevices {
		if (reserved[name] != nil || name == secretFilesDevice || launchPathConflict(device["path"])) &&
			!slices.Contains(owned, ownership.Field{Kind: ownership.Device, Name: name}) {
			return false
		}
	}
	return true
}

// StatusLaunchInstance renders the same desired launch fields using the
// existing journal binding. It never publishes or reads a launch contract.
func StatusLaunchInstance(desired manifest.Instance, live *api.Instance, volumes *LaunchVolumes, entry journal.Entry,
	hasSecretFiles bool,
) (manifest.Instance, error) {
	if volumes == nil || entry.Launch == nil || live == nil {
		return manifest.Instance{}, ErrLaunch
	}
	devices, err := launchDevices(volumes, *entry.Launch, live, hasSecretFiles)
	if err != nil {
		return manifest.Instance{}, err
	}
	return renderLaunch(desired, devices, launchCommand(*entry.Launch)), nil
}

func renderLaunch(instance manifest.Instance, reserved api.DevicesMap, command string) manifest.Instance {
	config := make(map[string]string)
	if instance.Spec.Incus.Config != nil {
		maps.Copy(config, *instance.Spec.Incus.Config)
	}
	config["oci.entrypoint"] = command
	// The controller verifies the current broker ACK before every start. A
	// daemon reboot must not bypass that gate or use a retired binding.
	config["boot.autostart"] = "false"
	config["boot.autorestart"] = "false"
	instance.Spec.Incus.Config = &config
	devices := make(map[string]map[string]string)
	if instance.Spec.Incus.Devices != nil {
		maps.Copy(devices, *instance.Spec.Incus.Devices)
	}
	maps.Copy(devices, reserved)
	instance.Spec.Incus.Devices = &devices
	instance.Spec.PowerState = "Unmanaged"
	return instance
}

func (a *Applier) provisionLaunch(ctx context.Context, spec manifest.InstanceFields, key manifest.Identity, rev journal.Revision,
	volumes *LaunchVolumes, entry journal.Entry, live *api.Instance, grant policy.Binding, publication policy.Revision,
) (journal.Launch, error) {
	original, origin, err := a.originalLaunch(ctx, spec, live)
	if err != nil {
		return journal.Launch{}, err
	}
	if previous := entry.Launch; previous != nil && previous.BindingID == grant.ID && previous.Origin == origin {
		if _, err := volumes.read(ctx, a.native, *previous); err != nil {
			return journal.Launch{}, ErrLaunchFile
		}
		return *previous, nil
	}
	argv, err := a.native.OCIArgv(ctx, &original)
	if err != nil {
		return journal.Launch{}, ErrLaunch
	}
	contract := initwrap.Contract{
		Version: policy.Version, BindingID: grant.ID, MinGeneration: publication.Generation,
		Socket: socketTarget + "/" + policy.SocketFile, Argv: argv, ExpectedEnv: slices.Sorted(maps.Keys(grant.Env)),
		ExpectedFiles: slices.Sorted(maps.Keys(grant.Files)),
	}
	data, err := contract.Encode()
	if err != nil {
		return journal.Launch{}, ErrLaunch
	}
	launch := journal.Launch{ResourceID: grant.ResourceID, BindingID: grant.ID, Generation: publication.Generation,
		Contract: journal.Hash(data), Origin: origin}
	if err := a.authorize(ctx, key, rev); err != nil {
		return journal.Launch{}, err
	}
	launch.Wrapper, err = volumes.provisionWrapper(ctx, a.native)
	if err != nil {
		return journal.Launch{}, err
	}
	if err := volumes.publish(launch, data); err != nil {
		return journal.Launch{}, ErrLaunchFile
	}
	// Verify the bytes through Incus as well, so a misconfigured writer mount
	// cannot cause startup with a contract from a different native volume.
	if _, err := volumes.read(ctx, a.native, launch); err != nil {
		return journal.Launch{}, ErrLaunchFile
	}
	if err := a.journal.RecordLaunch(ctx, key, rev, publication, launch); err != nil {
		return journal.Launch{}, err
	}
	return launch, nil
}

func (a *Applier) originalLaunch(ctx context.Context, spec manifest.InstanceFields, live *api.Instance) (api.Instance, journal.Digest, error) {
	original := *live
	original.ExpandedConfig = maps.Clone(live.ExpandedConfig)
	if original.ExpandedConfig == nil {
		original.ExpandedConfig = make(api.ConfigMap)
	}
	entrypoint, override := "", false
	if spec.Config != nil {
		entrypoint, override = (*spec.Config)["oci.entrypoint"]
	}
	if !override {
		profiles := live.Profiles
		if spec.Profiles != nil {
			profiles = *spec.Profiles
		}
		// Profiles are expanded in order. An explicit local value, including
		// an empty one, takes precedence over all profile values.
		config, err := a.profileConfig(ctx, profiles)
		if err != nil {
			return api.Instance{}, "", ErrLaunch
		}
		entrypoint = config["oci.entrypoint"]
	}
	original.ExpandedConfig["oci.entrypoint"] = entrypoint
	origin, err := digest([]string{live.Config["volatile.base_image"], entrypoint})
	return original, origin, err
}

// RevokeBound stops an owned app and releases its contract and socket mounts.
// The revoked wrapper stays in place, so a manual startup remains fail-closed.
func (a *Applier) RevokeBound(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if err != nil {
		return err
	}
	if entry.Launch == nil || entry.Applied == nil || !OwnedOCIInstance(live.instance) {
		return journal.ErrOwnership
	}
	if entry.Applied.Retained {
		return nil
	}
	if live.instance.StatusCode == api.Running {
		if !a.options.AllowPower {
			return ErrUnsupported
		}
		if err := a.power(ctx, key, rev, "Stopped", nil); err != nil {
			return err
		}
		entry, live, err = a.entryAndRead(ctx, key, rev)
		if err != nil {
			return err
		}
	}
	spec := manifest.InstanceFields{Type: api.InstanceTypeContainer}
	config := map[string]string{"boot.autostart": "false", "boot.autorestart": "false", "oci.entrypoint": launchCommand(*entry.Launch)}
	devices := make(map[string]map[string]string)
	for _, field := range entry.Applied.OwnedFields {
		switch field.Kind {
		case ownership.Config:
			if value, exists := live.instance.Config[field.Name]; exists && field.Name != "boot.autostart" && field.Name != "boot.autorestart" && field.Name != "oci.entrypoint" {
				config[field.Name] = value
			}
		case ownership.Device:
			if device, exists := live.instance.Devices[field.Name]; exists && field.Name != "ops-launch" && field.Name != "ops-socket" && field.Name != secretFilesDevice {
				devices[field.Name] = device
			}
		case ownership.Description:
			spec.Description = &live.instance.Description
		case ownership.Profiles:
			spec.Profiles = &live.instance.Profiles
		}
	}
	spec.Config = &config
	spec.Devices = &devices
	lifecycle := "Persistent"
	if entry.Applied.Lifecycle == journal.Disposable {
		lifecycle = "Disposable"
	}
	workload := manifest.Instance{Metadata: manifest.Metadata{Name: key.Name, Project: key.Project},
		Spec: manifest.InstanceSpec{PowerState: "Unmanaged", RootLifecycle: lifecycle, Incus: spec}}
	return a.instance(ctx, workload, rev, true)
}

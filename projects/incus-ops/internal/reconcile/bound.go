package reconcile

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"

	"github.com/sphr2k/incus-ops/internal/initwrap"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
	"github.com/sphr2k/incus-ops/internal/policy"
)

var ErrBindingRestartDisabled = errors.New("first secret binding requires permission to stop the running instance")

func (a *Applier) holdForBinding(ctx context.Context, spec manifest.InstanceSpec, key manifest.Identity, rev journal.Revision,
	entry journal.Entry, live resourceState,
) error {
	if !OwnedOCIInstance(live.instance) {
		return ErrUnsupported
	}
	running := live.instance.StatusCode == api.Running
	if running && (!a.options.AllowPower || spec.PowerState == "Unmanaged" ||
		(spec.PowerState != "Stopped" && (spec.AllowRestart == nil || !*spec.AllowRestart))) {
		return ErrBindingRestartDisabled
	}
	if err := a.disableNativeBoot(ctx, key, rev, entry, live); err != nil {
		return err
	}
	if !running {
		return nil
	}
	return a.power(ctx, key, rev, "Stopped", func(current resourceState) bool {
		return OwnedOCIInstance(current.instance) && nativeBootDisabled(current.instance)
	})
}

// nativeBootDisabled reports that neither a daemon start nor an unexpected exit
// can start the instance outside the reconciler's guarded paths.
func nativeBootDisabled(live *api.Instance) bool {
	return live.Config["boot.autostart"] == "false" && live.ExpandedConfig["boot.autostart"] == "false" &&
		!util.IsTrue(live.ExpandedConfig["boot.autorestart"])
}

// disableNativeBoot applies an owned boot.autostart/boot.autorestart=false
// override before a guarded launch, root replacement or prune. The normal
// update path restores the derived values afterwards.
func (a *Applier) disableNativeBoot(ctx context.Context, key manifest.Identity, rev journal.Revision,
	entry journal.Entry, live resourceState,
) error {
	if nativeBootDisabled(live.instance) {
		return nil
	}
	payload := live.instance.Writable()
	payload.Config = maps.Clone(payload.Config)
	payload.Restore, payload.Stateful = "", false
	fields := slices.Clone(entry.Applied.OwnedFields)
	for _, name := range []string{"boot.autostart", "boot.autorestart"} {
		field := ownership.Field{Kind: ownership.Config, Name: name}
		if !slices.Contains(fields, field) {
			if value, exists := live.instance.ExpandedConfig[name]; exists && value != "false" {
				return &ownership.ConflictError{Field: field}
			}
			fields = append(fields, field)
		}
		payload.Config[name] = "false"
	}
	postcondition, err := ownership.InstanceProjection(payload, fields)
	if err != nil {
		return err
	}
	request := journal.Request{
		Key: key, Revision: rev, Live: live.live(), Action: journal.Update,
		Lifecycle: entry.Applied.Lifecycle, RootSource: entry.Applied.RootSource, DesiredHash: live.marker.Desired,
		OwnedFields: fields, Postcondition: journal.Hash(postcondition),
	}
	return a.execute(ctx, plan{request: request, submit: func(ctx context.Context, marker journal.Marker) (uuid.UUID, error) {
		payload.Config = withMarker(payload.Config, marker, live.instance.Config[deletionPolicyKey])
		return a.native.UpdateInstance(ctx, key.Name, live.etag, payload)
	}})
}

// ChangedScopes names the activation scopes whose configuration changed.
type ChangedScopes struct {
	Restart, Live bool
	// Recover: the current run of a Restart-scoped binding has no confirmed
	// startup, so one authorized restart may bring it to the current outputs.
	Recover bool
}

// BoundRefresh supplies broker-side startup authorization and the activation
// of changed configuration. Native writes still run through the journal and
// guard.
type BoundRefresh struct {
	// Pacer paces the starts of this instance. Without it nothing is paced.
	Pacer *StartPacer
	// RecoverStartup rechecks the recovery of the current run right before
	// its stop. It returns the start of that run, which the stop must still
	// observe, and whether the recovery is due.
	RecoverStartup func(context.Context) (time.Time, bool)
	BeforeStart    func(context.Context) error
	// Changed reports the scopes of a fresh configuration change without
	// claiming it.
	Changed func(context.Context) ChangedScopes
	// Consume claims the change for the given activation
	// (policy.ActivationRestart or policy.ActivationLive). It reports whether
	// that activation must now be performed.
	Consume func(ctx context.Context, activation string) (bool, error)
	// ValidateLive verifies the already consumed claim immediately before exec.
	ValidateLive func(context.Context) error
	// LiveApplied confirms that the materializer applied the claimed Live
	// change.
	LiveApplied     func(context.Context) error
	StaticTreeFiles map[string]string
	// LiveTreeRoots are the outer targets of sensitive files and trees
	// declared Live. Their static siblings travel in the launch contract, so
	// changing them needs a restart that Live does not authorize.
	LiveTreeRoots []string
}

// liveStaticChanged reports whether the static files under a Live root differ
// between the contract the instance started with and the desired one.
func liveStaticChanged(started, desired map[string]string, roots []string) bool {
	under := func(files map[string]string) map[string]string {
		out := map[string]string{}
		for target, content := range files {
			for _, root := range roots {
				if target == root || strings.HasPrefix(target, root+"/") {
					out[target] = content
				}
			}
		}
		return out
	}
	return !maps.Equal(under(started), under(desired))
}

// RestartAuthorized reports whether the reconciler may restart a running
// instance to activate changed Restart-scoped configuration.
func RestartAuthorized(spec manifest.InstanceSpec, allowPower bool) bool {
	return allowPower && spec.PowerState == "Running" && spec.AllowRestart != nil && *spec.AllowRestart
}

// activation is what a running instance does about changed configuration.
type activation struct {
	// restart: a Restart scope changed and one restart is authorized. It
	// delivers every scope, so nothing is materialized separately.
	restart bool
	// recover: the current run of a Restart-scoped binding is unconfirmed and
	// one authorized restart brings it to the current outputs.
	recover bool
	// live: Live scopes changed and are materialized without restart, also
	// while a changed Restart scope waits for authorization.
	live bool
}

// plan decides the activation from the scopes that actually changed, never
// from what the binding merely contains. An instance that is stopped, or about
// to be stopped, reads the current configuration at its next start.
func (refresh *BoundRefresh) plan(ctx context.Context, spec manifest.InstanceSpec, running, allowPower bool) activation {
	if refresh == nil || refresh.Changed == nil || refresh.Consume == nil || refresh.LiveApplied == nil ||
		!running || spec.PowerState == "Stopped" {
		return activation{}
	}
	changed := refresh.Changed(ctx)
	if RestartAuthorized(spec, allowPower) {
		if changed.Restart {
			return activation{restart: true}
		}
		if changed.Recover && refresh.RecoverStartup != nil && refresh.Pacer != nil {
			return activation{recover: true}
		}
	}
	return activation{live: changed.Live}
}

// BoundInstance applies the rendered OCI configuration after broker ACK. Its
// applier guard is specific to the ready binding and runs again at submission.
func (a *Applier) BoundInstance(ctx context.Context, desired manifest.Instance, rev journal.Revision, volumes *LaunchVolumes,
	grant policy.Binding, publication policy.Revision, refresh *BoundRefresh,
) error {
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: desired.Metadata.Project, Name: desired.Metadata.Name}
	if !a.placedHere(desired.Spec.Placement) {
		return ErrGuard
	}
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
	if err := checkNetworkChange(live.instance, desired.Spec, appliedFields(entry), a.options.AllowPower); err != nil {
		return err
	}
	if err := volumes.validateNative(ctx, a.native); err != nil {
		return err
	}
	// Checked before a rebuild, a new launch contract or a stop touches the
	// current run.
	if err := a.checkSecretMounts(ctx, live.instance, len(grant.Files) > 0, grant.MountRoots); err != nil {
		return err
	}
	source, err := InstanceRootSource(desired, nil)
	if err != nil {
		return err
	}
	if desired.Spec.Incus.Source != nil {
		if source != entry.Applied.RootSource || changedRoot(entry, live) {
			entry, live, err = a.rebuild(ctx, desired, key, rev, entry, live, source, true)
			if err != nil {
				return err
			}
		}
	}
	if !safeLaunchFields(desired.Spec.Incus, live.instance, entry, volumes) {
		return ErrLaunch
	}
	var staticTreeFiles map[string]string
	if refresh != nil {
		staticTreeFiles = refresh.StaticTreeFiles
	}
	// Checked before a new contract replaces the one the instance started
	// with. Without that contract the comparison cannot be made, and nothing
	// may be replaced.
	if refresh != nil && len(refresh.LiveTreeRoots) > 0 && entry.Launch != nil &&
		live.instance.StatusCode == api.Running && desired.Spec.PowerState != "Stopped" {
		started, err := volumes.read(ctx, a.native, *entry.Launch)
		if err != nil {
			return ErrLaunchFile
		}
		if liveStaticChanged(started.StaticFiles, staticTreeFiles, refresh.LiveTreeRoots) {
			return ErrLiveFileUpdate
		}
	}
	launch, err := a.provisionLaunch(ctx, desired.Spec.Incus, key, rev, volumes, entry, live.instance, grant, publication, staticTreeFiles, desired.Spec.PreStart)
	if err != nil {
		return err
	}

	command := launchCommand(launch)
	projected := renderLaunch(desired, nil, command)
	defaults, err := InstanceImageDefaults(ctx, a.native.Client, live.instance, projected.Spec.Incus,
		len(grant.Files) > 0 || len(grant.MountRoots) > 0)
	if err != nil {
		return err
	}
	devices, err := launchDevices(volumes, launch, live.instance, defaults.withProcessIdentity(desired.Spec.Incus.Config),
		len(grant.Files) > 0, grant.MountRoots)
	if err != nil {
		return err
	}
	if err := a.checkFileTargets(ctx, live.instance, desired.Spec.Incus, appliedFields(entry)); err != nil {
		return err
	}
	if !sameRootPool(*live.instance, desired.Spec.Incus) {
		return ErrUnsupported
	}
	netChanged := networkChanged(live.instance, desired.Spec, appliedFields(entry))
	isRunning := live.instance.StatusCode == api.Running
	stop, err := planConfigurationStop(live.instance, desired.Spec, appliedFields(entry), a.liveFiles,
		a.options.AllowPower, netChanged, !matchesLaunch(live.instance, devices, command))
	if err != nil {
		return err
	}
	rendered := renderLaunch(desired, devices, command)
	_, stop, err = planInstanceConfiguration(*live.instance, rendered.Spec.Incus, appliedFields(entry), stop,
		configurationStopAllowed(desired.Spec, a.options.AllowPower), defaults.Local)
	if err != nil {
		return err
	}
	if stop {
		if err := a.power(ctx, key, rev, "Stopped", nil); err != nil {
			return err
		}
		isRunning = false
	}
	// recovering: this pass stops the unconfirmed run itself. Its start is the
	// same authorized restart, paced once by the recovery.
	recovering := false
	switch act := refresh.plan(ctx, desired.Spec, isRunning, a.options.AllowPower); {
	case act.live:
		changed, err := refresh.Consume(ctx, policy.ActivationLive)
		if err != nil {
			return err
		}
		if changed {
			if err := a.applyLiveConfiguration(ctx, key, rev, live, devices, command, refresh.ValidateLive); err != nil {
				return err
			}
			if err := refresh.LiveApplied(ctx); err != nil {
				return err
			}
		}
	case act.restart:
		if err := a.authorize(ctx, key, rev); err != nil {
			return err
		}
		restart, err := refresh.Consume(ctx, policy.ActivationRestart)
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
	case act.recover:
		if err := a.authorize(ctx, key, rev); err != nil {
			return err
		}
		if !refresh.Pacer.Admit(time.Now()) {
			return nil
		}
		startedAt, due := refresh.RecoverStartup(ctx)
		if !due {
			return nil
		}
		refresh.Pacer.Arm(time.Now())
		recovering = true
		// The stop observes the run that was judged unconfirmed. A run
		// replaced in between is not stopped.
		if err := a.applyPower(ctx, key, rev, "Stopped", func(current resourceState) bool {
			return OwnedOCIInstance(current.instance) && matchesLaunch(current.instance, devices, command) &&
				current.marker == live.marker && current.nativeUUID() == live.nativeUUID() &&
				current.instance.LastUsedAt.Equal(startedAt)
		}, nil, false, false); err != nil {
			return err
		}
		isRunning = false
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

	if err := a.instanceWithImage(ctx, rendered, rev, true, nil, defaults.Local); err != nil {
		return err
	}
	if desired.Spec.PowerState == "Unmanaged" {
		return nil
	}
	if !a.options.AllowPower {
		return ErrUnsupported
	}
	if desired.Spec.PowerState == "Stopped" {
		return a.power(ctx, key, rev, "Stopped", nil)
	}
	if _, err := volumes.read(ctx, a.native, launch); err != nil {
		return ErrLaunchFile
	}
	if err := volumes.verifyWrapper(ctx, a.native, launch); err != nil {
		return err
	}
	// Admission and the pacing wait are checked at dispatch, after the
	// fenced grant. A recovery has paced its restart already.
	beforeStart := func(ctx context.Context) error {
		paced := refresh != nil && refresh.Pacer != nil && !recovering
		if paced && !refresh.Pacer.Admit(time.Now()) {
			return ErrStartPaced
		}
		if refresh != nil && refresh.BeforeStart != nil {
			if err := refresh.BeforeStart(ctx); err != nil {
				return err
			}
		}
		if paced {
			refresh.Pacer.Arm(time.Now())
		}
		return nil
	}
	return a.applyPower(ctx, key, rev, "Running", func(current resourceState) bool {
		return OwnedOCIInstance(current.instance) && matchesLaunch(current.instance, devices, command) &&
			!util.IsTrue(current.instance.ExpandedConfig["boot.autorestart"])
	}, beforeStart, false, false)
}

// A Live claim is retryable, but it does not authorize an exec against a
// replacement or a workload whose launch changed while the claim was pending.
func (a *Applier) applyLiveConfiguration(ctx context.Context, key manifest.Identity, rev journal.Revision,
	prior resourceState, devices api.DevicesMap, command string, validateClaim func(context.Context) error,
) error {
	current, err := a.read(ctx, key)
	if err != nil {
		return err
	}
	if !OwnedOCIInstance(current.instance) || current.instance.StatusCode != api.Running ||
		current.marker != prior.marker || current.nativeUUID() == "" || current.nativeUUID() != prior.nativeUUID() ||
		!current.instance.LastUsedAt.Equal(prior.instance.LastUsedAt) || !matchesLaunch(current.instance, devices, command) {
		return journal.ErrStale
	}
	uid, uidErr := strconv.ParseUint(current.instance.ExpandedConfig["oci.uid"], 10, 32)
	gid, gidErr := strconv.ParseUint(current.instance.ExpandedConfig["oci.gid"], 10, 32)
	if uidErr != nil || gidErr != nil {
		return ErrLaunchMount
	}
	if err := a.authorize(ctx, key, rev); err != nil {
		return err
	}
	if validateClaim == nil {
		return ErrGuard
	}
	if err := validateClaim(ctx); err != nil {
		return err
	}
	return a.native.MaterializeInstance(ctx, key.Name, uint32(uid), uint32(gid), contractTarget+"/"+contractFile)
}

func OwnedOCIInstance(live *api.Instance) bool {
	return live != nil && !live.Ephemeral && (live.StatusCode == api.Stopped || live.StatusCode == api.Running) &&
		live.Type == string(api.InstanceTypeContainer) &&
		(live.Config["image.type"] == "oci" || util.IsTrue(live.ExpandedConfig["volatile.container.oci"]))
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
	hasSecretFiles bool, defaults InstanceDefaults, mountRoots ...string,
) (manifest.Instance, bool, error) {
	if volumes == nil || entry.Launch == nil || live == nil {
		return manifest.Instance{}, false, ErrLaunch
	}
	devices, err := launchDevices(volumes, *entry.Launch, live, defaults.withProcessIdentity(desired.Spec.Incus.Config), hasSecretFiles, mountRoots)
	if err != nil {
		return manifest.Instance{}, false, err
	}
	command := launchCommand(*entry.Launch)
	return renderLaunch(desired, devices, command), !matchesLaunch(live, devices, command), nil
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

func compilePreStart(steps []manifest.PreStartStep) ([]initwrap.PreStartStep, error) {
	if len(steps) == 0 {
		return nil, nil
	}
	out := make([]initwrap.PreStartStep, 0, len(steps))
	for _, s := range steps {
		d := manifest.DefaultPreStartTimeout
		if s.Timeout != "" {
			var err error
			d, err = time.ParseDuration(s.Timeout)
			if err != nil {
				return nil, ErrLaunch
			}
		}
		passEnv := true
		if s.PassWorkloadEnv != nil {
			passEnv = *s.PassWorkloadEnv
		}
		out = append(out, initwrap.PreStartStep{
			Name:            s.Name,
			Argv:            slices.Clone(s.Argv),
			WorkingDir:      s.WorkingDir,
			UnlessExists:    s.UnlessExists,
			OnlyIfExists:    s.OnlyIfExists,
			TimeoutSeconds:  int(d / time.Second),
			Env:             maps.Clone(s.Env),
			PassWorkloadEnv: passEnv,
		})
	}
	return out, nil
}

func (a *Applier) provisionLaunch(ctx context.Context, spec manifest.InstanceFields, key manifest.Identity, rev journal.Revision,
	volumes *LaunchVolumes, entry journal.Entry, live *api.Instance, grant policy.Binding, publication policy.Revision,
	staticTreeFiles map[string]string, preStartSteps []manifest.PreStartStep,
) (journal.Launch, error) {
	original, origin, err := a.originalLaunch(ctx, spec, live)
	if err != nil {
		return journal.Launch{}, err
	}
	argv, err := a.native.OCIArgv(ctx, &original)
	if err != nil {
		return journal.Launch{}, ErrLaunch
	}
	var liveFiles []string
	for target, mode := range grant.FileActivations {
		if mode == policy.ActivationLive {
			liveFiles = append(liveFiles, target)
		}
	}
	slices.Sort(liveFiles)
	preStart, err := compilePreStart(preStartSteps)
	if err != nil {
		return journal.Launch{}, err
	}
	contract := initwrap.Contract{
		Version: policy.Version, BindingID: grant.ID, MinGeneration: publication.Generation,
		Socket: socketTarget + "/" + policy.SocketFile, Argv: argv, ExpectedEnv: slices.Sorted(maps.Keys(grant.Env)),
		ExpectedFiles: slices.Sorted(maps.Keys(grant.Files)),
		LiveFiles:     liveFiles,
		MountRoots:    slices.Clone(grant.MountRoots),
		StaticFiles:   maps.Clone(staticTreeFiles),
		PreStart:      preStart,
	}
	data, err := contract.Encode()
	if err != nil {
		return journal.Launch{}, ErrLaunch
	}
	contractHash := journal.Hash(data)
	if previous := entry.Launch; previous != nil && previous.BindingID == grant.ID && previous.Origin == origin {
		reuse := contract
		reuse.MinGeneration = previous.Generation
		if reuseData, err := reuse.Encode(); err == nil && previous.Contract == journal.Hash(reuseData) {
			if _, err := volumes.read(ctx, a.native, *previous); err != nil {
				return journal.Launch{}, ErrLaunchFile
			}
			return *previous, nil
		}
	}
	launch := journal.Launch{ResourceID: grant.ResourceID, BindingID: grant.ID, Generation: publication.Generation,
		Contract: contractHash, Origin: origin}
	if err := a.authorize(ctx, key, rev); err != nil {
		return journal.Launch{}, err
	}
	launch.Wrapper, err = volumes.provisionWrapper(ctx, a.native)
	if err != nil {
		return journal.Launch{}, err
	}
	if err := volumes.publish(ctx, launch, data); err != nil {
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
		profiles := ownership.InstanceProfiles(*live, spec)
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

// RevokedInstance projects the launch fields intentionally kept after revocation.
func RevokedInstance(desired manifest.Instance, live *api.Instance, launch *journal.Launch) manifest.Instance {
	if launch != nil {
		devices := make(api.DevicesMap)
		if wrapper := live.Devices["ops-init"]; wrapper != nil {
			devices["ops-init"] = wrapper
		}
		result := renderLaunch(desired, devices, launchCommand(*launch))
		result.Spec.PowerState = desired.Spec.PowerState
		return result
	}
	config := make(map[string]string)
	if desired.Spec.Incus.Config != nil {
		maps.Copy(config, *desired.Spec.Incus.Config)
	}
	config["boot.autostart"] = "false"
	if live.Config["boot.autorestart"] == "false" {
		config["boot.autorestart"] = "false"
	}
	desired.Spec.Incus.Config = &config
	return desired
}

// RevokeBound holds an owned app after revocation. A previously installed
// wrapper stays in place while the contract and socket mounts are removed.
func (a *Applier) RevokeBound(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if err != nil {
		return err
	}
	if entry.Applied == nil || !OwnedOCIInstance(live.instance) {
		return journal.ErrOwnership
	}
	if entry.Applied.Retained {
		return nil
	}
	if entry.Launch == nil {
		return a.holdForBinding(ctx, manifest.InstanceSpec{PowerState: "Stopped"}, key, rev, entry, live)
	}
	if live.instance.StatusCode == api.Running {
		if !a.options.AllowPower {
			return ErrUnsupported
		}
		if err := a.applyPower(ctx, key, rev, "Stopped", nil, nil, true, false); err != nil {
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
	desired, err := digest(spec)
	if err != nil {
		return err
	}
	request := journal.Request{
		Key: key, Revision: rev, Live: live.live(), Lifecycle: entry.Applied.Lifecycle,
		RootSource: entry.Applied.RootSource, DesiredHash: desired, RevokeBinding: true,
	}
	update, changed, err := instanceUpdate(request, live, spec, entry, a, live.instance.Config[deletionPolicyKey])
	if err != nil || !changed {
		return err
	}
	return a.execute(ctx, update)
}

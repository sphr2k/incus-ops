package reconcile

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/osarch"
	"github.com/lxc/incus/v7/shared/units"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// StageInstance provisions or holds an OCI instance before its first grant.
// The staging guard never authorizes a start.
func (a *Applier) StageInstance(ctx context.Context, instance manifest.Instance, rev journal.Revision) error {
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: instance.Metadata.Project, Name: instance.Metadata.Name}
	if !a.placedHere(instance.Spec.Placement) {
		return ErrGuard
	}
	entry, live, err := a.readDeclaredInstance(ctx, key, rev)
	if errors.Is(err, journal.ErrOwnership) {
		entry, live, err = a.adoptDeclared(ctx, Adoption{Key: key, Instance: &instance, Bound: true}, rev)
	}
	if err != nil {
		return err
	}
	if err := checkNetworkChange(live.instance, instance.Spec, appliedFields(entry), a.options.AllowPower); err != nil {
		return err
	}
	if entry.Applied != nil && entry.Applied.Retained {
		if !HeldOCIInstance(live.instance) ||
			live.instance.ExpandedDevices["ops-launch"] != nil || live.instance.ExpandedDevices["ops-socket"] != nil {
			return ErrLaunch
		}
		return a.journal.ResumeBound(ctx, key, rev, live.marker)
	}
	spec := instance.Spec.Incus
	request := journal.Request{Key: key, Revision: rev, Live: live.live(), Lifecycle: journal.Persistent}
	switch instance.Spec.RootLifecycle {
	case "Persistent":
	case "Disposable":
		request.Lifecycle = journal.Disposable
	default:
		return ErrUnsupported
	}
	if spec.Source != nil {
		if spec.Source.Protocol != "oci" {
			return ErrUnsupported
		}
		request.RootSource, err = digest(spec.Source)
		if err != nil {
			return err
		}
	}
	if live.instance != nil {
		if request.RootSource != "" && (entry.Applied.RootSource != request.RootSource || changedRoot(entry, live)) {
			entry, live, err = a.rebuild(ctx, instance, key, rev, entry, live, request.RootSource, true)
			if err != nil {
				return err
			}
		}
		return a.holdForBinding(ctx, instance.Spec, key, rev, entry, live)
	}
	if spec.Source == nil {
		return ErrUnsupported
	}
	instance.Spec.Incus = heldFields(spec)
	request.DesiredHash, err = digest(instance.Spec)
	if err != nil {
		return err
	}
	created, err := a.instanceCreate(ctx, request, instance.Spec.Incus, instance.Spec.RegistryTarget, instance.Spec.DeletionPolicy)
	if err != nil {
		return err
	}
	return a.execute(ctx, created)
}

func heldFields(spec manifest.InstanceFields) manifest.InstanceFields {
	config := make(map[string]string)
	if spec.Config != nil {
		maps.Copy(config, *spec.Config)
	}
	config["boot.autostart"] = "false"
	config["boot.autorestart"] = "false"
	spec.Config = &config
	return spec
}

// HeldOCIInstance identifies the safe pre-launch state for a policy grant.
func HeldOCIInstance(live *api.Instance) bool {
	return live != nil && !live.Ephemeral && live.StatusCode == api.Stopped &&
		live.Type == string(api.InstanceTypeContainer) &&
		(live.Config["image.type"] == "oci" || live.ExpandedConfig["volatile.container.oci"] == "true") &&
		live.Config["boot.autostart"] == "false" && live.ExpandedConfig["boot.autostart"] == "false"
}

// Instance reconciles one validated desired instance. Dependency and binding
// readiness are supplied by the guard. Provisioning never starts an instance.
func (a *Applier) Instance(ctx context.Context, instance manifest.Instance, rev journal.Revision) error {
	return a.instance(ctx, instance, rev, false)
}

func (a *Applier) instance(ctx context.Context, instance manifest.Instance, rev journal.Revision, wrapped bool) error {
	return a.instanceWithImage(ctx, instance, rev, wrapped, nil)
}

func (a *Applier) DiskInstance(ctx context.Context, instance manifest.Instance, rev journal.Revision, image manifest.ImageSpec) error {
	spec := instance.Spec
	if image.Source.Disk == nil || spec.Incus.Source != nil || spec.Incus.Type != api.InstanceTypeVM ||
		spec.RootLifecycle != "Persistent" || spec.UpdatePolicy != "Manual" ||
		spec.Incus.Architecture == nil || *spec.Incus.Architecture != image.Architecture {
		return ErrUnsupported
	}
	return a.instanceWithImage(ctx, instance, rev, false, &image)
}

func (a *Applier) instanceWithImage(ctx context.Context, instance manifest.Instance, rev journal.Revision, wrapped bool,
	disk *manifest.ImageSpec, imageDefaults ...api.ConfigMap,
) error {
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: instance.Metadata.Project, Name: instance.Metadata.Name}
	if !a.placedHere(instance.Spec.Placement) {
		return ErrGuard
	}
	entry, live, err := a.readDeclaredInstance(ctx, key, rev)
	if errors.Is(err, journal.ErrOwnership) {
		entry, live, err = a.adoptDeclared(ctx, Adoption{Key: key, Instance: &instance, Bound: wrapped, disk: disk}, rev)
	}
	if err != nil {
		return err
	}
	state := instance.Spec.PowerState
	if state != "Running" && state != "Stopped" && state != "Unmanaged" {
		return ErrUnsupported
	}
	if state != "Unmanaged" && !a.options.AllowPower {
		return ErrUnsupported
	}
	switch instance.Spec.RootLifecycle {
	case "Persistent", "Disposable":
	default:
		return ErrUnsupported
	}
	lifecycle := journal.Persistent
	if instance.Spec.RootLifecycle == "Disposable" {
		lifecycle = journal.Disposable
	}
	if !wrapped {
		if err := checkNetworkChange(live.instance, instance.Spec, appliedFields(entry), a.options.AllowPower); err != nil {
			return err
		}
	}
	spec := instance.Spec.Incus
	if err := a.checkFileTargets(ctx, live.instance, spec, appliedFields(entry)); err != nil {
		return err
	}
	request := journal.Request{Key: key, Revision: rev, Live: live.live(), Lifecycle: lifecycle}
	request.DesiredHash, err = digest(instance.Spec)
	if err != nil {
		return err
	}
	request.RootSource, err = InstanceRootSource(instance, disk)
	if err != nil {
		return err
	}
	if disk != nil {
		if live.instance != nil && request.RootSource != entry.Applied.RootSource {
			return ErrImageChanged
		}
		if live.instance == nil {
			fingerprint, err := a.stageDisk(ctx, key, rev, request.RootSource, *disk, a.options.PrepareDisk)
			if err != nil {
				return err
			}
			spec.Source = &manifest.ImageSource{Type: "image", Fingerprint: fingerprint}
			request.BaseImage = journal.Digest(fingerprint)
		}
	}
	if live.instance == nil {
		created, err := a.instanceCreate(ctx, request, spec, instance.Spec.RegistryTarget, instance.Spec.DeletionPolicy)
		if err != nil {
			return err
		}
		if err := a.execute(ctx, created); err != nil {
			return err
		}
	} else {
		if request.RootSource == "" {
			request.RootSource = entry.Applied.RootSource
		}
		if instance.APIVersion == manifest.LifecycleVersion && entry.Applied.Lifecycle != lifecycle {
			if request.RootSource != entry.Applied.RootSource {
				return ErrImageChanged
			}
			if err := a.journal.AdoptLifecycle(ctx, key, rev, live.live(), lifecycle); err != nil {
				return err
			}
			entry, err = a.journal.Get(ctx, key)
			if err != nil {
				return err
			}
		}
		request.Live = live.live()
		if request.RootSource != entry.Applied.RootSource || changedRoot(entry, live) {
			entry, live, err = a.rebuild(ctx, instance, key, rev, entry, live, request.RootSource, wrapped)
			if err != nil {
				return err
			}
			request.Live = live.live()
		}
		if live.instance.Ephemeral || (live.instance.StatusCode != api.Running && live.instance.StatusCode != api.Stopped) {
			return ErrUnsupported
		}
		var defaults api.ConfigMap
		if len(imageDefaults) > 0 {
			defaults = imageDefaults[0]
		} else {
			nativeDefaults, err := InstanceImageDefaults(ctx, a.native.Client, live.instance, spec, false)
			if err != nil {
				return err
			}
			defaults = nativeDefaults.Local
		}
		netChanged := !wrapped && networkChanged(live.instance, instance.Spec, appliedFields(entry))
		stop, err := planConfigurationStop(live.instance, instance.Spec, appliedFields(entry), a.liveFiles, a.options.AllowPower, netChanged, false)
		if err != nil {
			return err
		}
		_, stop, err = planInstanceConfiguration(*live.instance, spec, appliedFields(entry), stop,
			configurationStopAllowed(instance.Spec, a.options.AllowPower), defaults)
		if err != nil {
			return err
		}
		if stop {
			if err := a.powerDeclared(ctx, key, rev, instance.Spec, "Stopped"); err != nil {
				return err
			}
			entry, live, err = a.entryAndRead(ctx, key, rev)
			if err != nil {
				return err
			}
			request.Live = live.live()
		}
		updated, changed, err := instanceUpdate(request, live, spec, entry, a, instance.Spec.DeletionPolicy, defaults)
		if err != nil {
			return err
		}
		if changed {
			if err := a.execute(ctx, updated); err != nil {
				return err
			}
		}
	}
	if state == "Unmanaged" {
		return nil
	}
	return a.powerDeclared(ctx, key, rev, instance.Spec, state)
}

func (a *Applier) instanceCreate(ctx context.Context, request journal.Request, spec manifest.InstanceFields, private *policy.RegistryTarget, deletion string) (plan, error) {
	payload, ok := spec.CreatePayload(request.Key.Name)
	if !ok || !immutableImage(payload.Source) {
		return plan{}, ErrUnsupported
	}
	if payload.Source.Protocol == "oci" {
		if payload.Type != api.InstanceTypeContainer {
			return plan{}, ErrUnsupported
		}
		payload.Source.Mode = "pull"
	} else if request.Lifecycle == journal.Disposable {
		return plan{}, ErrUnsupported
	}
	request.Action = journal.Create
	request.OwnedFields = createFields(payload.Config, payload.Devices, spec.Description != nil, spec.Profiles != nil)
	raw, err := ownership.InstanceProjection(payload.InstancePut, request.OwnedFields)
	if err != nil {
		return plan{}, err
	}
	request.Postcondition = journal.Hash(raw)
	if private != nil {
		fingerprint, err := a.stagePrivateOCI(ctx, request.Key, request.Revision, payload.Source,
			request.RootSource, payload.Architecture, *private)
		if err != nil {
			return plan{}, err
		}
		request.BaseImage = journal.Digest(fingerprint)
		payload.Source = api.InstanceSource{Type: "image", Fingerprint: fingerprint}
	} else if payload.Source.Protocol == "oci" {
		local, err := a.native.ProjectImages(ctx)
		if err != nil {
			return plan{}, err
		}
		if local {
			architecture := payload.Architecture
			if architecture != "" {
				id, err := osarch.ArchitectureID(architecture)
				if err != nil {
					return plan{}, ErrUnsupported
				}
				architecture, err = osarch.ArchitectureName(id)
				if err != nil {
					return plan{}, ErrUnsupported
				}
			}
			fingerprint, err := a.stageOCIImage(ctx, request.Key, request.Revision, payload.Source, request.RootSource, architecture, false)
			if err != nil {
				return plan{}, err
			}
			request.BaseImage = journal.Digest(fingerprint)
			payload.Source = api.InstanceSource{Type: "image", Fingerprint: fingerprint}
		}
	}
	return plan{request: request, preflight: a.privateOCIAdmission(request.Revision, private), submit: func(ctx context.Context, marker journal.Marker) (uuid.UUID, error) {
		payload.Config = withMarker(payload.Config, marker, deletion)
		return a.native.CreateInstance(ctx, payload)
	}}, nil
}

func instanceUpdate(request journal.Request, live resourceState, spec manifest.InstanceFields, entry journal.Entry, a *Applier, deletion string, imageDefaults ...api.ConfigMap) (plan, bool, error) {
	planned, err := planInstanceUpdate(*live.instance, spec, appliedFields(entry), imageDefaults...)
	if err == nil && planned.Changed && !safeInstanceUpdate(*live.instance, planned.Payload) {
		return plan{}, false, ErrUnsupported
	}
	if err != nil {
		return plan{}, false, err
	}
	request.Action = journal.Update
	request.OwnedFields = planned.Fields
	fields := ownership.ProjectionFields(appliedFields(entry), planned.Fields)
	raw, err := ownership.InstanceProjection(planned.Payload, fields)
	if err != nil {
		return plan{}, false, err
	}
	request.Postcondition = journal.Hash(raw)
	// The deletion key is drift too: an update writes a missing or different
	// value even when nothing else changed.
	if !planned.Changed && live.marker.Desired == request.DesiredHash &&
		slices.Equal(planned.Fields, entry.Applied.OwnedFields) && !entry.Applied.Retained &&
		live.instance.Config[deletionPolicyKey] == deletion {
		return plan{}, false, nil
	}
	payload := planned.Payload
	return plan{request: request, submit: func(ctx context.Context, marker journal.Marker) (uuid.UUID, error) {
		payload.Config = withMarker(payload.Config, marker, deletion)
		return a.native.UpdateInstance(ctx, request.Key.Name, live.etag, payload)
	}}, true, nil
}

func (a *Applier) power(ctx context.Context, key manifest.Identity, rev journal.Revision, desired string, check func(resourceState) bool) error {
	return a.applyPower(ctx, key, rev, desired, check, nil, false, false)
}

// powerDeclared applies the declared power state. A stop that a clean request
// left running is forced by a later pass when forcedStopAllowed holds.
func (a *Applier) powerDeclared(ctx context.Context, key manifest.Identity, rev journal.Revision, spec manifest.InstanceSpec, desired string) error {
	return a.applyPower(ctx, key, rev, desired, nil, nil, false, forcedStopAllowed(key, spec, a.options.AllowPower))
}

// forcedStopAllowed reports whether a clean stop that left the instance running
// may be followed by a forced stop: the declaration must permit a restart, and
// a management role is never forced.
func forcedStopAllowed(key manifest.Identity, spec manifest.InstanceSpec, allowPower bool) bool {
	return networkChangeAllowed(spec, allowPower) && !manifest.ManagementName(key.Name)
}

func (a *Applier) applyPower(ctx context.Context, key manifest.Identity, rev journal.Revision, desired string,
	check func(resourceState) bool, before func(context.Context) error, revokeBinding, forceable bool,
) error {
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if err != nil {
		return err
	}
	if entry.Applied == nil || live.instance == nil || live.instance.Ephemeral {
		return journal.ErrOwnership
	}
	if check != nil && !check(live) {
		return ErrLaunch
	}
	target, action := api.Running, "start"
	if desired == "Stopped" {
		target, action = api.Stopped, "stop"
	}
	current := live.instance.StatusCode
	if current == target {
		a.stops.forget(key)
		return nil
	}
	if current != api.Running && current != api.Stopped {
		return ErrUnsupported
	}
	fields := entry.Applied.OwnedFields
	postcondition, err := powerProjection(live.instance, fields, target)
	if err != nil {
		return err
	}
	request := journal.Request{
		Key: key, Revision: rev, Live: live.live(), Action: journal.Power, RevokeBinding: revokeBinding,
		Lifecycle: entry.Applied.Lifecycle, DesiredHash: entry.Applied.Marker.Desired,
		Postcondition: postcondition, OwnedFields: fields, RootSource: entry.Applied.RootSource,
	}
	request.PowerTarget = desired
	// A clean stop that ended without an effect for this incarnation is
	// retried once as a forced stop, when the declaration permits it.
	force := forceable && desired == "Stopped" && a.stops.failedStop(key, live.marker)
	err = a.execute(ctx, plan{request: request, priorPower: current, preflight: before, check: check, submit: func(ctx context.Context, _ journal.Marker) (uuid.UUID, error) {
		if force {
			return a.native.ForceStop(ctx, key.Name)
		}
		return a.native.ChangePower(ctx, key.Name, action)
	}})
	a.stops.noteStop(key, live.marker, desired == "Stopped", err)
	return err
}

func safeInstanceUpdate(live api.Instance, payload api.InstancePut) bool {
	if live.StatusCode == api.Stopped {
		return true
	}
	if !slices.Equal(live.Profiles, payload.Profiles) || !maps.EqualFunc(live.Devices, payload.Devices, maps.Equal) {
		return false
	}
	hot := func(key string) bool {
		if strings.HasPrefix(key, "user.") {
			return true
		}
		switch key {
		case "boot.autostart", "boot.autostart.priority", "boot.autostart.delay", "boot.autorestart", "security.protection.delete":
			return true
		default:
			return live.Type == string(api.InstanceTypeContainer) && ownership.InstanceLimit(key)
		}
	}
	for key, before := range live.Config {
		if after, set := payload.Config[key]; (!set || after != before) && !hot(key) {
			return false
		}
	}
	for key := range payload.Config {
		if _, set := live.Config[key]; !set && !hot(key) {
			return false
		}
	}
	return true
}

// Volume applies a retained custom volume. Existing volume size changes are
// limited to an explicitly verifiable increase.
func (a *Applier) Volume(ctx context.Context, volume manifest.StorageVolume, rev journal.Revision) error {
	// In cluster mode the local volume is keyed by the member it is placed
	// on, which is this applier's member.
	key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: volume.Metadata.Project,
		Pool: volume.Spec.Pool, Name: volume.Metadata.Name, Member: a.memberID()}
	if !a.placedHere(volume.Spec.Placement) {
		return ErrGuard
	}
	entry, live, err := a.workloadRead(ctx, key, rev)
	if errors.Is(err, journal.ErrOwnership) {
		entry, live, err = a.adoptDeclared(ctx, Adoption{Key: key, Volume: &volume}, rev)
	}
	if err != nil {
		return err
	}
	// The scoped read verifies the marker and recorded creation time. A
	// no-op needs no pool scan. execute checks inventory before dispatch.
	spec := volume.Spec.Incus
	deletion := volume.Spec.DeletionPolicy
	desired, err := digest(volume.Spec)
	if err != nil {
		return err
	}
	req := journal.Request{Key: key, Revision: rev, Live: live.live(), DesiredHash: desired, Lifecycle: journal.Persistent}
	planned, err := PlanVolume(live.volume, key.Name, spec, appliedFields(entry))
	if err != nil {
		return err
	}
	if planned.Action == PlanCreate {
		payload := planned.Create
		req.Action = journal.Create
		req.OwnedFields = planned.Fields
		raw, err := ownership.VolumeProjection(payload.StorageVolumePut, req.OwnedFields)
		if err != nil {
			return err
		}
		req.Postcondition = journal.Hash(raw)
		return a.execute(ctx, plan{request: req, submit: func(ctx context.Context, marker journal.Marker) (uuid.UUID, error) {
			payload.Config = withMarker(payload.Config, marker, deletion)
			return a.native.CreateVolume(ctx, key.Pool, payload)
		}})
	}
	// A key that differs from the declared policy is drift, not a no-op.
	keyed := live.volume.Config[deletionPolicyKey] == deletion
	if !planned.Changed && live.marker.Desired == req.DesiredHash &&
		slices.Equal(planned.Fields, entry.Applied.OwnedFields) && !entry.Applied.Retained && keyed {
		return nil
	}
	if entry.Applied.VolumeCreatedAt == "" {
		return journal.ErrOwnership
	}
	payload := planned.Update
	req.Action, req.OwnedFields = journal.Update, planned.Fields
	raw, err := ownership.VolumeProjection(payload, ownership.ProjectionFields(appliedFields(entry), planned.Fields))
	if err != nil {
		return err
	}
	req.Postcondition = journal.Hash(raw)
	if !planned.Changed && live.marker.Desired == req.DesiredHash && !entry.Applied.Retained && keyed {
		return a.recordObserved(ctx, req, live, req.Postcondition)
	}
	return a.execute(ctx, plan{request: req, submit: func(ctx context.Context, marker journal.Marker) (uuid.UUID, error) {
		payload.Config = withMarker(payload.Config, marker, deletion)
		return a.native.UpdateVolume(ctx, key.Pool, key.Name, live.etag, payload)
	}})
}

func safeVolumeSize(before, after string) bool {
	if before == after {
		return true
	}
	initial, err := units.ParseByteSizeString(before)
	if err != nil || initial <= 0 {
		return false
	}
	target, err := units.ParseByteSizeString(after)
	return err == nil && target >= initial
}

func createFields(config api.ConfigMap, devices api.DevicesMap, description, profiles bool) []ownership.Field {
	fields := make([]ownership.Field, 0, len(config)+len(devices)+2)
	for key := range config {
		fields = append(fields, ownership.Field{Kind: ownership.Config, Name: key})
	}
	for key := range devices {
		fields = append(fields, ownership.Field{Kind: ownership.Device, Name: key})
	}
	if description {
		fields = append(fields, ownership.Field{Kind: ownership.Description})
	}
	if profiles {
		fields = append(fields, ownership.Field{Kind: ownership.Profiles})
	}
	return fields
}

// withMarker writes the ownership marker and the deletion policy that the
// write applies. An empty policy keeps the object without the key, which grants
// no deletion.
func withMarker(config api.ConfigMap, marker journal.Marker, deletion string) api.ConfigMap {
	config = maps.Clone(config)
	if config == nil {
		config = make(api.ConfigMap)
	}
	maps.Copy(config, marker.Values())
	if deletion == "" {
		delete(config, deletionPolicyKey)
	} else {
		config[deletionPolicyKey] = deletion
	}
	return config
}

func immutableImage(source api.InstanceSource) bool {
	if source.Type != "image" {
		return false
	}
	if source.Protocol == "" {
		return source.Server == "" && source.Alias == "" && hexDigest(source.Fingerprint)
	}
	image, hash, digest := strings.Cut(source.Alias, "@sha256:")
	return source.Protocol == "oci" && digest && image != "" &&
		!strings.Contains(image, "@") && hexDigest(hash) && source.Fingerprint == ""
}

func hexDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func (s resourceState) project(fields []ownership.Field, action journal.Action) (journal.Digest, error) {
	if action == journal.Rebuild {
		return rebuildResult(s.instance)
	}
	if s.instance != nil {
		var status api.StatusCode
		if action == journal.Power {
			status = s.instance.StatusCode
		}
		return instanceProjection(s.instance.Writable(), fields, status)
	}
	raw, err := ownership.VolumeProjection(s.volume.Writable(), fields)
	if err != nil {
		return "", err
	}
	return journal.Hash(raw), nil
}

// A power request does not write container resource limits. They can drift
// before verification and are repaired by a separate conditional update.
func powerProjection(instance *api.Instance, fields []ownership.Field, status api.StatusCode) (journal.Digest, error) {
	if instance.Type == string(api.InstanceTypeContainer) {
		fields = slices.DeleteFunc(slices.Clone(fields), func(field ownership.Field) bool {
			return field.Kind == ownership.Config && ownership.InstanceLimit(field.Name)
		})
	}
	return instanceProjection(instance.Writable(), fields, status)
}

func instanceProjection(instance api.InstancePut, fields []ownership.Field, power api.StatusCode) (journal.Digest, error) {
	raw, err := ownership.InstanceProjection(instance, fields)
	if err != nil {
		return "", err
	}
	if power == 0 {
		return journal.Hash(raw), nil
	}
	return journal.Hash(append(raw, []byte("\n"+power.String())...)), nil
}

// A normal instance update cannot migrate the root disk between pools.
func sameRootPool(live api.Instance, spec manifest.InstanceFields) bool {
	if spec.Devices == nil {
		return true
	}
	for _, existing := range live.ExpandedDevices {
		if existing["type"] != "disk" || existing["path"] != "/" {
			continue
		}
		for _, desired := range *spec.Devices {
			if desired["type"] == "disk" && desired["path"] == "/" && desired["pool"] != existing["pool"] {
				return false
			}
		}
	}
	return true
}

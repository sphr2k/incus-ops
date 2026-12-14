package reconcile

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// RebuildApprovalRequired exposes an opaque confirmation for the current plan.
// A different revision, native incarnation or plan cannot reuse it.
type RebuildApprovalRequired struct {
	Confirmation journal.Digest
	From, To     string
}

func (e *RebuildApprovalRequired) Error() string {
	return fmt.Sprintf("%s (approval %s)", ErrImageChanged, e.Confirmation)
}
func (e *RebuildApprovalRequired) Unwrap() error { return ErrImageChanged }

// RootRebuildCandidate checks the visible prerequisites for an in-place root
// rebuild. The applier must still verify native attachments, the staged image
// and submission authority.
func RootRebuildCandidate(spec manifest.InstanceSpec, name string, applied *journal.Applied, live *api.Instance, allowPower bool) (api.InstanceSource, bool) {
	payload, validSource := spec.Incus.CreatePayload(name)
	eligible := allowPower && spec.UpdatePolicy == "RecreateRoot" && spec.RootLifecycle == "Disposable" &&
		spec.AllowRestart != nil && *spec.AllowRestart && (spec.PowerState == "Running" || spec.PowerState == "Stopped") &&
		applied != nil && applied.Lifecycle == journal.Disposable && !applied.Retained && validSource &&
		payload.Source.Protocol == "oci" && immutableImage(payload.Source) && OwnedOCIInstance(live) && rebuildable(live)
	return payload.Source, eligible
}

func (a *Applier) rebuild(ctx context.Context, desired manifest.Instance, key manifest.Identity, rev journal.Revision,
	entry journal.Entry, live resourceState, targetSource journal.Digest, bound bool,
) (journal.Entry, resourceState, error) {
	spec := desired.Spec
	source, eligible := RootRebuildCandidate(spec, key.Name, entry.Applied, live.instance, a.options.AllowPower)
	if !eligible {
		return entry, live, ErrImageChanged
	}
	if !WorkloadQuiescent(ctx, a.native) {
		return entry, live, ErrRecovery
	}
	if err := a.checkRebuild(ctx, desired.Spec.Incus, entry, live, bound); err != nil {
		return entry, live, err
	}
	var fingerprint string
	var err error
	if spec.RegistryTarget != nil {
		fingerprint, err = a.stagePrivateOCI(ctx, key, rev, source, targetSource, live.instance.Architecture, *spec.RegistryTarget)
	} else {
		fingerprint, err = a.stageOCIImage(ctx, key, rev, source, targetSource, live.instance.Architecture, true)
	}
	if err != nil {
		return entry, live, err
	}
	projected, cleanup, err := a.planRebuildConfig(ctx, key, rev, entry, live, fingerprint)
	if err != nil {
		return entry, live, err
	}
	previousFingerprint := live.instance.Config["volatile.base_image"]
	previous, err := a.native.OCIImageProcess(ctx, previousFingerprint)
	if err != nil {
		return entry, live, incusapi.ErrOCIImage
	}
	target := previous
	if fingerprint != previousFingerprint {
		target, err = a.native.OCIImageProcess(ctx, fingerprint)
		if err != nil {
			return entry, live, incusapi.ErrOCIImage
		}
	}
	p, err := a.rebuildPlan(ctx, desired, key, rev, entry, projected, targetSource, fingerprint, previous, target, bound)
	if err != nil {
		return entry, live, err
	}
	confirmation := journal.RebuildConfirmation(p.request)
	if previousFingerprint != fingerprint && desired.APIVersion != manifest.LifecycleVersion && !slices.Contains(a.options.RebuildApprovals, confirmation) {
		return entry, live, &RebuildApprovalRequired{Confirmation: confirmation, From: live.instance.Config["volatile.base_image"], To: fingerprint}
	}
	if cleanup != nil {
		if err := a.execute(ctx, *cleanup); err != nil {
			return entry, live, err
		}
		entry, live, err = a.entryAndRead(ctx, key, rev)
		if err != nil {
			return entry, live, err
		}
		if rebuildSubject(live.instance) != p.request.RebuildSubject {
			return entry, live, ErrGuard
		}
		p.request.Live = live.live()
	}
	if previousFingerprint == fingerprint {
		p.request.Member = a.memberID()
		p.request.ConfirmRebuild = confirmation
		actual, err := rebuildResult(live.instance)
		if err != nil || actual != p.request.Postcondition {
			return entry, live, ErrRecovery
		}
		if err := a.recordObserved(ctx, p.request, live, actual); err != nil {
			return entry, live, err
		}
		return a.entryAndRead(ctx, key, rev)
	}
	// A daemon start during the replacement must not start the old or a
	// half-replaced root. Hold native boot off after approval; the update path
	// restores the derived values once the new root is in place.
	if !nativeBootDisabled(live.instance) {
		if err := a.disableNativeBoot(ctx, key, rev, entry, live); err != nil {
			return entry, live, err
		}
		if entry, live, err = a.entryAndRead(ctx, key, rev); err != nil {
			return entry, live, err
		}
	}
	if live.instance.StatusCode == api.Running {
		before := p.request.RebuildSubject
		if rebuildSubject(live.instance) != before {
			return entry, live, ErrGuard
		}
		if err := a.power(ctx, key, rev, "Stopped", func(r resourceState) bool {
			return canRebuild(r.instance) && rebuildSubject(r.instance) == before
		}); err != nil {
			return entry, live, err
		}
		entry, live, err = a.entryAndRead(ctx, key, rev)
		if err != nil {
			return entry, live, err
		}
		if err := a.checkRebuild(ctx, desired.Spec.Incus, entry, live, bound); err != nil {
			return entry, live, err
		}
		// Native profiles, attachments and authorization still need fresh
		// checks. Only reuse immutable image metadata for the same subject.
		if rebuildSubject(live.instance) != before {
			return entry, live, ErrGuard
		}
		p, err = a.rebuildPlan(ctx, desired, key, rev, entry, live, targetSource, fingerprint, previous, target, bound)
		if err != nil {
			return entry, live, err
		}
		if revised := journal.RebuildConfirmation(p.request); revised != confirmation {
			return entry, live, &RebuildApprovalRequired{Confirmation: revised, From: live.instance.Config["volatile.base_image"], To: fingerprint}
		}
	}
	p.request.ConfirmRebuild = confirmation
	if a.member.ID != uuid.Nil {
		p.request.Member = a.memberID()
	}
	if err := a.execute(ctx, p); err != nil {
		return entry, live, err
	}
	return a.entryAndRead(ctx, key, rev)
}

// rebuildable checks the replacement subject without native boot settings,
// which the controller holds off itself before stopping the instance.
func rebuildable(instance *api.Instance) bool {
	return OwnedOCIInstance(instance) && !instance.Stateful && hexDigest(instance.Config["volatile.base_image"]) &&
		!util.IsTrue(instance.ExpandedConfig["security.protection.delete"])
}

func canRebuild(instance *api.Instance) bool {
	return rebuildable(instance) && nativeBootDisabled(instance)
}

func (a *Applier) checkRebuild(ctx context.Context, desired manifest.InstanceFields, entry journal.Entry, live resourceState, bound bool) error {
	instance := live.instance
	if !rebuildable(instance) || a.native.CheckVolumeProject(ctx) != nil {
		return ErrUnsupported
	}
	if err := a.native.CheckRebuild(ctx, instance.Name); err != nil {
		return errors.Join(ErrUnsupported, err)
	}
	root := false
	for name, device := range instance.ExpandedDevices {
		if device["type"] != "disk" {
			continue
		}
		if device["path"] == "/" && device["pool"] != "" && device["source"] == "" {
			root = true
			continue
		}
		if bound && (name == "ops-init" || name == "ops-launch" || name == "ops-socket") && device["readonly"] == "true" {
			continue
		}
		declared := desired.Devices != nil && maps.Equal((*desired.Devices)[name], device)
		// During recovery, a superseding revision can remove or replace a
		// previously managed attachment. It remains mounted through the root
		// replacement and is changed by the current configuration planner.
		managed := changedRoot(entry, live) &&
			slices.Contains(appliedFields(entry), ownership.Field{Kind: ownership.Device, Name: name})
		if (!declared && !managed) || !launchVolumeName.MatchString(device["pool"]) || device["path"] == "" || path.Clean(device["path"]) == "/" {
			return ErrUnsupported
		}
		if strings.HasPrefix(name, "ops-file-") && device["readonly"] == "true" &&
			a.native.CheckFileProjection(ctx, device["pool"], device["source"], live.marker.Controller) {
			continue
		}
		// Other disks must be retained custom volumes. Host paths, arbitrary
		// volume subpaths and remote devices are blocked.
		if !launchVolumeName.MatchString(device["source"]) {
			return ErrUnsupported
		}
		volume, _, err := a.native.GetCustomVolume(ctx, device["pool"], device["source"])
		if err != nil || volume == nil || volume.Type != "custom" || volume.ContentType != "filesystem" ||
			(volume.Project != "" && volume.Project != a.native.Project()) {
			return ErrUnsupported
		}
	}
	if !root {
		return ErrUnsupported
	}
	return nil
}

func (a *Applier) stageOCIImage(ctx context.Context, key manifest.Identity, rev journal.Revision, source api.InstanceSource,
	targetSource journal.Digest, architecture string, replacement bool,
) (string, error) {
	imageKey, err := digest([]string{string(targetSource), architecture})
	if err != nil {
		return "", err
	}
	current, err := a.journal.StagedImage(ctx, imageKey)
	if err != nil {
		return "", err
	}
	if current != "" {
		err := a.native.LocalOCIImage(ctx, string(current), architecture, replacement)
		if err == nil {
			return string(current), nil
		}
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			return "", incusapi.ErrOCIImage
		}
	}
	if err := a.authorize(ctx, key, rev); err != nil {
		return "", err
	}
	fingerprint, err := a.native.ImportOCIImage(ctx, source, architecture, replacement)
	if err != nil {
		return "", err
	}
	if err := a.journal.RecordStagedImage(ctx, rev, imageKey, journal.Digest(fingerprint)); err != nil {
		return "", err
	}
	return fingerprint, nil
}

func (a *Applier) rebuildPlan(ctx context.Context, desired manifest.Instance, key manifest.Identity, rev journal.Revision,
	entry journal.Entry, live resourceState, targetSource journal.Digest, fingerprint string,
	previous, target incusapi.OCIProcess, bound bool,
) (plan, error) {
	updated := *live.instance
	updated.Config = maps.Clone(live.instance.Config)
	updated.ExpandedConfig = maps.Clone(live.instance.ExpandedConfig)
	for name, value := range previous.Defaults() {
		if updated.Config[name] == value {
			delete(updated.Config, name)
		}
	}
	profiles, err := a.profileConfig(ctx, live.instance.Profiles)
	if err != nil {
		return plan{}, err
	}
	for name, value := range target.Defaults() {
		if updated.Config[name] == "" && profiles[name] == "" {
			updated.Config[name] = value
		}
	}
	updated.Config["volatile.base_image"] = fingerprint
	updated.StatusCode = api.Stopped
	if bound {
		original, _, err := a.originalLaunch(ctx, desired.Spec.Incus, &updated)
		if err != nil {
			return plan{}, err
		}
		if _, err := target.LaunchArgs(ctx, &original); err != nil {
			return plan{}, ErrLaunch
		}
	}
	postcondition, err := rebuildResult(&updated)
	if err != nil {
		return plan{}, err
	}
	request := journal.Request{
		Key: key, Revision: rev, Live: live.live(), Action: journal.Rebuild,
		DesiredHash: live.marker.Desired, Postcondition: postcondition, RebuildSubject: rebuildSubject(live.instance),
		RootSource: targetSource, BaseImage: journal.Digest(fingerprint),
		OwnedFields: entry.Applied.OwnedFields, Lifecycle: entry.Applied.Lifecycle,
	}
	return plan{request: request, preflight: a.privateOCIAdmission(rev, desired.Spec.RegistryTarget), check: func(r resourceState) bool {
		return canRebuild(r.instance) && r.instance.StatusCode == api.Stopped && rebuildSubject(r.instance) == request.RebuildSubject
	}, submit: func(ctx context.Context, _ journal.Marker) (uuid.UUID, error) {
		return a.native.RebuildInstance(ctx, key.Name, fingerprint, updated.Architecture)
	}}, nil
}

func (a *Applier) profileConfig(ctx context.Context, names []string) (api.ConfigMap, error) {
	config := make(api.ConfigMap)
	for _, name := range names {
		profile, _, err := a.native.GetProfile(ctx, name)
		if err != nil || profile == nil || profile.Name != name {
			return nil, ErrRead
		}
		maps.Copy(config, profile.Config)
	}
	return config, nil
}

// Native stop may update volatile counters. The approval instead commits to
// the existing root image, incarnation and stable native configuration.
func rebuildSubject(instance *api.Instance) journal.Digest {
	state, _ := digest(struct {
		Original journal.Digest
		Expanded api.ConfigMap
	}{rebuildStateHash(instance), stableRebuildConfig(instance.ExpandedConfig)})
	return state
}

func rebuildResult(instance *api.Instance) (journal.Digest, error) {
	if !OwnedOCIInstance(instance) || instance.StatusCode != api.Stopped {
		return "", ErrRecovery
	}
	return rebuildStateHash(instance), nil
}

func rebuildStateHash(instance *api.Instance) journal.Digest {
	state, _ := digest(struct {
		Fingerprint, UUID, Architecture, Description string
		Created                                      time.Time
		Local, Expanded                              api.DevicesMap
		Profiles                                     []string
		Config                                       api.ConfigMap
	}{instance.Config["volatile.base_image"], instance.Config["volatile.uuid"], instance.Architecture, instance.Description,
		instance.CreatedAt, instance.Devices, instance.ExpandedDevices, instance.Profiles, stableRebuildConfig(instance.Config)})
	return state
}

func stableRebuildConfig(config api.ConfigMap) api.ConfigMap {
	stable := make(api.ConfigMap)
	for name, value := range config {
		// Boot settings are controller-derived and held off during replacement;
		// they do not identify the approved root.
		if !strings.HasPrefix(name, "volatile.") && !strings.HasPrefix(name, "image.") &&
			name != "boot.autostart" && name != "boot.autorestart" {
			stable[name] = value
		}
	}
	return stable
}

func changedRoot(entry journal.Entry, live resourceState) bool {
	return live.instance != nil && entry.Applied != nil && entry.Applied.BaseImage != "" &&
		string(entry.Applied.BaseImage) != live.instance.Config["volatile.base_image"]
}

// planRebuildConfig projects defaults left by the old root. If current
// desired still selects this root, fill its missing defaults. A superseding
// rebuild receives a clean input and applies defaults for its own image.
func (a *Applier) planRebuildConfig(ctx context.Context, key manifest.Identity, rev journal.Revision,
	entry journal.Entry, live resourceState, fingerprint string,
) (resourceState, *plan, error) {
	if !changedRoot(entry, live) {
		return live, nil, nil
	}
	if !a.options.AllowPower || entry.Applied.Lifecycle != journal.Disposable || !canRebuild(live.instance) ||
		live.instance.StatusCode != api.Stopped || !WorkloadQuiescent(ctx, a.native) {
		return live, nil, ErrRecovery
	}
	previous, err := a.native.OCIImageProcess(ctx, string(entry.Applied.BaseImage))
	if err != nil {
		return live, nil, err
	}
	// The native root can change before Incus updates its OCI defaults.
	current := fingerprint == live.instance.Config["volatile.base_image"]
	payload := live.instance.Writable()
	payload.Config = maps.Clone(payload.Config)
	payload.Restore, payload.Stateful = "", false
	candidates := previous.Defaults()
	for name, value := range candidates {
		if payload.Config[name] == value {
			delete(payload.Config, name)
		}
	}
	if current {
		target, err := a.native.OCIImageProcess(ctx, live.instance.Config["volatile.base_image"])
		if err != nil {
			return live, nil, err
		}
		profiles, err := a.profileConfig(ctx, live.instance.Profiles)
		if err != nil {
			return live, nil, err
		}
		for name, value := range target.Defaults() {
			if payload.Config[name] == "" && profiles[name] == "" {
				payload.Config[name] = value
			}
			candidates[name] = value
		}
	}
	if !maps.Equal(payload.Config, live.instance.Config) {
		fields := slices.Clone(entry.Applied.OwnedFields)
		for name := range candidates {
			if payload.Config[name] != live.instance.Config[name] {
				field := ownership.Field{Kind: ownership.Config, Name: name}
				if !slices.Contains(fields, field) {
					fields = append(fields, field)
				}
			}
		}
		postcondition, err := ownership.InstanceProjection(payload, fields)
		if err != nil {
			return live, nil, err
		}
		request := journal.Request{
			Key: key, Revision: rev, Live: live.live(), Action: journal.Update,
			Lifecycle: entry.Applied.Lifecycle, RootSource: entry.Applied.RootSource, DesiredHash: live.marker.Desired,
			OwnedFields: fields, Postcondition: journal.Hash(postcondition),
		}
		// Track native defaults for readback, but keep ownership with Incus.
		p := plan{request: request, submit: func(ctx context.Context, marker journal.Marker) (uuid.UUID, error) {
			payload.Config = withMarker(payload.Config, marker, live.instance.Config[deletionPolicyKey])
			return a.native.UpdateInstance(ctx, key.Name, live.etag, payload)
		}}
		projected := *live.instance
		projected.InstancePut = payload
		projected.ExpandedConfig = maps.Clone(live.instance.ExpandedConfig)
		for name := range candidates {
			if value, ok := payload.Config[name]; ok {
				projected.ExpandedConfig[name] = value
			} else if _, wasLocal := live.instance.Config[name]; wasLocal {
				delete(projected.ExpandedConfig, name)
			}
		}
		live.instance = &projected
		return live, &p, nil
	}
	return live, nil, nil
}

package reconcile

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

var ErrAdoptionApproval = errors.New("explicit adoption approval required")
var ErrAdoptionUnavailable = errors.New("native resource cannot be adopted")

// Adoption reviews or takes ownership of an existing instance or volume. The
// caller supplies the target from its accepted Git snapshot.
type Adoption struct {
	Key      manifest.Identity
	Instance *manifest.Instance
	Volume   *manifest.StorageVolume
	Bound    bool
	disk     *manifest.ImageSpec
}

func (a *Applier) Adopt(ctx context.Context, target Adoption, rev journal.Revision, approvals []journal.Digest) (journal.Digest, error) {
	key := target.Key
	if err := a.authorize(ctx, key, rev); err != nil {
		return "", err
	}
	entry, err := a.journal.Get(ctx, key)
	if err != nil {
		return "", err
	}
	live, err := a.read(ctx, key)
	if err != nil {
		return "", err
	}
	if entry.Applied != nil {
		if live.present() && live.marker == entry.Applied.Marker && matchesVolumeTime(entry.Applied, live) &&
			(entry.Applied.NativeUUID == "" || entry.Applied.NativeUUID == live.nativeUUID()) {
			return "", nil
		}
		return "", journal.ErrOwnership
	}
	if !live.present() {
		return "", ErrAdoptionUnavailable
	}
	if live.marker != (journal.Marker{}) {
		return "", journal.ErrOwnership
	}
	p, err := a.adoptionPlan(ctx, target, rev, live, false)
	if err != nil {
		return "", err
	}
	approval := a.journal.AdoptionConfirmation(p.request)
	if !slices.Contains(approvals, approval) {
		return approval, ErrAdoptionApproval
	}
	p.request.ConfirmAdopt = approval
	return "", a.execute(ctx, p)
}

func (a *Applier) adoptionPlan(ctx context.Context, target Adoption, rev journal.Revision, live resourceState, declared bool) (plan, error) {
	key := target.Key
	req := journal.Request{Key: key, Revision: rev, Live: live.live(), Action: journal.Adopt, Lifecycle: journal.Persistent}
	p := plan{}
	var err error
	switch {
	case target.Instance != nil && live.instance != nil:
		instance := live.instance
		spec := target.Instance.Spec
		fields := spec.Incus
		if instance.Ephemeral || instance.Stateful || (instance.StatusCode != api.Running && instance.StatusCode != api.Stopped) ||
			instance.Type != string(fields.Type) ||
			(fields.Architecture != nil && *fields.Architecture != instance.Architecture) {
			return plan{}, ErrAdoptionUnavailable
		}
		switch spec.RootLifecycle {
		case "Persistent":
		case "Disposable":
			if !declared || fields.Source == nil || fields.Source.Protocol != "oci" {
				return plan{}, ErrAdoptionUnavailable
			}
			req.Lifecycle = journal.Disposable
		default:
			return plan{}, ErrAdoptionUnavailable
		}
		if target.Bound && (!HeldOCIInstance(instance) ||
			instance.ExpandedDevices["ops-launch"] != nil || instance.ExpandedDevices["ops-socket"] != nil) {
			return plan{}, ErrAdoptionUnavailable
		}
		req.RootSource, err = InstanceRootSource(*target.Instance, target.disk)
		if err != nil {
			return plan{}, err
		}
		if req.RootSource != "" {
			fingerprint, err := a.adoptionImage(ctx, target, req, instance, declared)
			if err != nil {
				return plan{}, err
			}
			if !hexDigest(fingerprint) || fingerprint != instance.Config["volatile.base_image"] {
				return plan{}, ErrAdoptionUnavailable
			}
		}
		payload := instance.Writable()
		if fields.Config != nil {
			req.OwnedFields = createFields(*fields.Config, nil, false, false)
		}
		var devices api.DevicesMap
		if fields.Devices != nil {
			devices = *fields.Devices
		}
		req.OwnedFields = append(req.OwnedFields, createFields(nil, devices, fields.Description != nil, fields.Profiles != nil)...)
		req.DesiredHash, err = digest(spec)
		p.submit = func(ctx context.Context, marker journal.Marker) (uuid.UUID, error) {
			payload.Config = withMarker(payload.Config, marker, spec.DeletionPolicy)
			return a.native.UpdateInstance(ctx, key.Name, live.etag, payload)
		}
	case target.Volume != nil && live.volume != nil:
		spec := target.Volume.Spec
		if live.volume.ContentType != spec.Incus.ContentType {
			return plan{}, ErrAdoptionUnavailable
		}
		var config api.ConfigMap
		if spec.Incus.Config != nil {
			config = *spec.Incus.Config
		}
		req.OwnedFields = createFields(config, nil, spec.Incus.Description != nil, false)
		req.DesiredHash, err = digest(spec)
		payload := live.volume.Writable()
		p.submit = func(ctx context.Context, marker journal.Marker) (uuid.UUID, error) {
			payload.Config = withMarker(payload.Config, marker, spec.DeletionPolicy)
			return a.native.UpdateVolume(ctx, key.Pool, key.Name, live.etag, payload)
		}
	default:
		return plan{}, ErrAdoptionUnavailable
	}
	if err != nil {
		return plan{}, err
	}
	req.AdoptionSubject = adoptionSubject(live)
	if req.AdoptionSubject == "" {
		return plan{}, ErrAdoptionUnavailable
	}
	req.Postcondition, err = live.project(req.OwnedFields, journal.Adopt)
	p.request = req
	p.check = func(current resourceState) bool {
		return adoptionSubject(current) == req.AdoptionSubject && (req.RootSource == "" ||
			current.instance != nil && current.instance.Config["volatile.base_image"] == live.instance.Config["volatile.base_image"])
	}
	return p, err
}

// A registry or disk digest is not the native image fingerprint. Resolve
// the declared artifact without changing the existing instance or its power.
func (a *Applier) adoptionImage(ctx context.Context, target Adoption, req journal.Request, instance *api.Instance, declared bool) (string, error) {
	spec := target.Instance.Spec
	fields := spec.Incus
	if fields.Source != nil && fields.Source.Protocol == "" {
		return fields.Source.Fingerprint, nil
	}
	if !declared || instance.Architecture == "" || !hexDigest(instance.Config["volatile.base_image"]) {
		return "", ErrAdoptionUnavailable
	}
	if !a.native.AuthoritativeInventory(ctx) {
		return "", journal.ErrOwnership
	}
	if target.disk != nil {
		return a.stageDisk(ctx, req.Key, req.Revision, req.RootSource, *target.disk, a.options.PrepareDisk)
	}
	payload, ok := fields.CreatePayload(req.Key.Name)
	if !ok || payload.Source.Protocol != "oci" || !immutableImage(payload.Source) || instance.Type != string(api.InstanceTypeContainer) {
		return "", ErrAdoptionUnavailable
	}
	if private := spec.RegistryTarget; private != nil {
		return a.stagePrivateOCI(ctx, req.Key, req.Revision, payload.Source, req.RootSource, instance.Architecture, *private)
	}
	return a.stageOCIImage(ctx, req.Key, req.Revision, payload.Source, req.RootSource, instance.Architecture, false)
}

func adoptionSubject(live resourceState) journal.Digest {
	type identity struct {
		Created     time.Time
		Description string
		Stateful    bool
		Power       api.StatusCode
	}
	var native identity
	switch {
	case live.instance != nil:
		v := live.instance
		native = identity{Created: v.CreatedAt, Description: v.Description, Stateful: v.Stateful, Power: v.StatusCode}
	case live.volume != nil:
		v := live.volume
		native = identity{Created: v.CreatedAt, Description: v.Description}
	}
	if native.Created.IsZero() {
		return ""
	}
	value, _ := digest(native)
	return value
}

// An unrecorded creation and a sole copy can be indistinguishable.
// Adopt by declared name with a new ID, never with inherited authority.
func (a *Applier) adoptDeclared(ctx context.Context, target Adoption, rev journal.Revision) (journal.Entry, resourceState, error) {
	key := target.Key
	entry, err := a.journal.Get(ctx, key)
	if err != nil {
		return entry, resourceState{}, err
	}
	if entry.Applied != nil || entry.Launch != nil {
		return entry, resourceState{}, journal.ErrOwnership
	}
	live, err := a.read(ctx, key)
	if err != nil {
		return entry, live, err
	}
	if !live.present() {
		return entry, live, journal.ErrOwnership
	}
	if live.marker != (journal.Marker{}) {
		binding := a.journal.Binding()
		if live.marker.Controller != binding.Controller || live.marker.Source != binding.Source {
			return entry, live, journal.ErrOwnership
		}
		if !WorkloadQuiescent(ctx, a.native) {
			return entry, live, ErrRecovery
		}
		entries, err := a.journal.List(ctx)
		if err != nil {
			return entry, live, err
		}
		for _, other := range entries {
			if other.Applied != nil && other.Applied.Marker.Resource == live.marker.Resource {
				return entry, live, journal.ErrOwnership
			}
		}
	}
	p, err := a.adoptionPlan(ctx, target, rev, live, true)
	if err != nil {
		return entry, live, err
	}
	p.preflight = func(ctx context.Context) error {
		if !a.native.AuthoritativeInventory(ctx) {
			return journal.ErrOwnership
		}
		if live.instance != nil {
			return a.checkInstanceAdoption(ctx, key, live.nativeUUID(), live.marker)
		}
		if volumeCreatedAt(live.volume) == "" {
			return journal.ErrOwnership
		}
		return nil // execute checks the scoped volume inventory.
	}
	p.request.ConfirmAdopt = a.journal.AdoptionConfirmation(p.request)
	if err := a.execute(ctx, p); err != nil {
		return entry, live, err
	}
	return a.entryAndRead(ctx, key, rev)
}

func (a *Applier) checkInstanceAdoption(ctx context.Context, key manifest.Identity, incarnation string, expected journal.Marker) error {
	if incarnation == "" {
		return journal.ErrOwnership
	}
	// A rename followed by local marker removal must not transfer an
	// already assigned incarnation to another declaration.
	entries, err := a.journal.List(ctx)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Key == key || entry.Key.Kind != manifest.InstanceKind {
			continue
		}
		if entry.Applied != nil && entry.Applied.NativeUUID == incarnation {
			return journal.ErrOwnership
		}
	}
	items, err := a.native.ListIdentityInstances(ctx)
	if err != nil {
		return errors.Join(ErrRead, err)
	}
	found := false
	for i := range items {
		item := &items[i]
		if (resourceState{instance: item}).nativeUUID() != incarnation {
			if expected.Resource != uuid.Nil && item.Config["user.incus-ops.resource-id"] == expected.Resource.String() {
				return journal.ErrOwnership
			}
			continue
		}
		marker, err := journal.ReadMarker(item.Config)
		if found || item.Name != key.Name || err != nil || marker != expected {
			return journal.ErrOwnership
		}
		found = true
	}
	if !found {
		return journal.ErrOwnership
	}
	return nil
}

package reconcile

import (
	"context"
	"errors"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func WorkloadQuiescent(ctx context.Context, native *incusapi.Writer) bool {
	return native.NoActiveProjectOperations(ctx)
}

// ObserveDeclared checks current attribution before publishing a grant.
// It never writes to Incus or transfers authority between incarnations.
func (a *Applier) ObserveDeclared(ctx context.Context, key manifest.Identity, rev journal.Revision) (journal.Entry, error) {
	entry, _, err := a.workloadRead(ctx, key, rev)
	return entry, err
}

func (a *Applier) workloadRead(ctx context.Context, key manifest.Identity, rev journal.Revision) (journal.Entry, resourceState, error) {
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if !errors.Is(err, journal.ErrOwnership) || entry.Applied == nil || (key.Kind == manifest.InstanceKind && entry.Applied.Member != a.memberID()) {
		return entry, live, err
	}
	prior := entry.Applied
	if !live.present() {
		if entry.Launch != nil || !WorkloadQuiescent(ctx, a.native) || !a.workloadIdentityAbsent(ctx, key, entry) {
			return entry, live, err
		}
		if err := a.authorize(ctx, key, rev); err != nil {
			return entry, live, err
		}
		if err := a.journal.ForgetAbsent(ctx, key, rev, prior.Marker); err != nil {
			return entry, live, err
		}
		return a.entryAndRead(ctx, key, rev)
	}
	// A native update may have changed the desired hash before readback.
	// Only the same incarnation can refresh the recorded projection.
	marker := live.marker
	marker.Desired = prior.Marker.Desired
	if marker != prior.Marker || prior.Retained ||
		(live.instance != nil && (prior.NativeUUID == "" || prior.NativeUUID != live.nativeUUID())) ||
		(live.volume != nil && (prior.VolumeCreatedAt == "" || !matchesVolumeTime(prior, live))) ||
		!WorkloadQuiescent(ctx, a.native) {
		return entry, live, err
	}
	if live.volume != nil {
		if err := a.checkVolumeInventory(ctx, key, live); err != nil {
			return entry, live, err
		}
	}
	latest, err := a.read(ctx, key)
	if err != nil || latest.live() != live.live() {
		return entry, live, ErrRead
	}
	projection, err := latest.project(prior.OwnedFields, journal.Update)
	if err != nil {
		return entry, live, err
	}
	req := journal.Request{Key: key, Member: prior.Member, Revision: rev, Action: journal.Update, Live: latest.live(), DesiredHash: latest.marker.Desired,
		OwnedFields: prior.OwnedFields, Postcondition: projection, RootSource: prior.RootSource, Lifecycle: prior.Lifecycle}
	req.Live.Marker = prior.Marker
	if err := a.recordObserved(ctx, req, latest, projection); err != nil {
		return entry, live, err
	}
	return a.entryAndRead(ctx, key, rev)
}

func (a *Applier) workloadIdentityAbsent(ctx context.Context, key manifest.Identity, entry journal.Entry) bool {
	tracking := ""
	incarnation := ""
	if entry.Applied != nil {
		tracking = entry.Applied.Marker.Resource.String()
		incarnation = entry.Applied.NativeUUID
	}
	switch key.Kind {
	case manifest.InstanceKind:
		return a.native.ProveProjectInstanceIdentityAbsent(ctx, key.Name, incarnation, tracking)
	case manifest.StorageVolumeKind:
		items, err := a.native.ListLocalCustomVolumes(ctx, key.Pool, a.member.ID)
		if err != nil {
			return false
		}
		for _, item := range items {
			if item.Name == "" || item.Type != "custom" || (item.Project != "" && item.Project != key.Project) ||
				item.Name == key.Name || item.Config["user.incus-ops.resource-id"] == tracking {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// A create can become visible before its response reaches the controller.
// Reconstruct the expected projection without issuing another native write.
func (a *Applier) observeCreated(ctx context.Context, target Adoption, rev journal.Revision, live resourceState) error {
	key := target.Key
	binding := a.journal.Binding()
	if live.marker.Controller != binding.Controller || live.marker.Source != binding.Source {
		return journal.ErrOwnership
	}
	if !WorkloadQuiescent(ctx, a.native) {
		return ErrRecovery
	}
	req := journal.Request{Key: key, Revision: rev, Action: journal.Create, Lifecycle: journal.Persistent}
	var expected resourceState
	var err error
	switch {
	case target.Instance != nil && live.instance != nil:
		spec := target.Instance.Spec
		if target.Bound {
			if !HeldOCIInstance(live.instance) || live.instance.ExpandedDevices["ops-launch"] != nil || live.instance.ExpandedDevices["ops-socket"] != nil {
				return ErrLaunch
			}
			spec.Incus = heldFields(spec.Incus)
		}
		req.Member = a.memberID()
		req.RootSource, err = InstanceRootSource(*target.Instance, target.disk)
		if err != nil {
			return err
		}
		req.DesiredHash, err = digest(spec)
		if err != nil {
			return err
		}
		if spec.RootLifecycle == "Disposable" {
			req.Lifecycle = journal.Disposable
		}
		fields := spec.Incus
		if target.disk != nil {
			fingerprint, err := a.journal.StagedImage(ctx, req.RootSource)
			if err != nil || fingerprint == "" {
				return ErrRecovery
			}
			fields.Source = &manifest.ImageSource{Type: "image", Fingerprint: string(fingerprint)}
		}
		payload, ok := fields.CreatePayload(key.Name)
		if !ok || live.instance.Ephemeral || live.instance.Stateful || string(payload.Type) != live.instance.Type ||
			(payload.Source.Fingerprint != "" && payload.Source.Fingerprint != live.instance.Config["volatile.base_image"]) {
			return journal.ErrOwnership
		}
		if err := a.checkInstanceAdoption(ctx, key, live.nativeUUID(), live.marker); err != nil {
			return err
		}
		req.OwnedFields = createFields(payload.Config, payload.Devices, fields.Description != nil, fields.Profiles != nil)
		expected.instance = &api.Instance{InstancePut: payload.InstancePut}
	case target.Volume != nil && live.volume != nil:
		spec := target.Volume.Spec
		req.DesiredHash, err = digest(spec)
		if err != nil {
			return err
		}
		if spec.Incus.ContentType != live.volume.ContentType || volumeCreatedAt(live.volume) == "" {
			return journal.ErrOwnership
		}
		if err := a.checkVolumeInventory(ctx, key, live); err != nil {
			return err
		}
		payload := spec.Incus.CreatePayload(key.Name)
		req.OwnedFields = createFields(payload.Config, nil, spec.Incus.Description != nil, false)
		expected.volume = &api.StorageVolume{StorageVolumePut: payload.StorageVolumePut}
	default:
		return journal.ErrOwnership
	}
	req.Postcondition, err = expected.project(req.OwnedFields, journal.Create)
	if err != nil {
		return err
	}
	current, err := a.read(ctx, key)
	if err != nil || current.live() != live.live() {
		return ErrRead
	}
	actual, err := current.project(req.OwnedFields, journal.Create)
	if err != nil {
		return err
	}
	return a.recordObserved(ctx, req, current, actual)
}

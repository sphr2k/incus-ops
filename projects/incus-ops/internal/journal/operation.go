package journal

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// NextMarker checks current admission and returns the proposed native ownership
// marker. A new resource gets an incarnation ID. The store is unchanged.
func (j *Journal) NextMarker(ctx context.Context, req Request) (Marker, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return Marker{}, err
	}
	if _, err := ownership.CanonicalFields(req.Key, req.OwnedFields); err != nil {
		return Marker{}, err
	}
	entry, err := j.readEntry(ctx, req.Key)
	if err != nil {
		return Marker{}, err
	}
	resource, err := j.checkRequest(ctx, req, &entry)
	if err != nil {
		return Marker{}, err
	}
	if resource == uuid.Nil {
		resource, err = uuid.NewRandom()
		if err != nil {
			return Marker{}, ErrUnavailable
		}
	}
	return Marker{Controller: j.binding.Controller, Source: j.binding.Source, Resource: resource, Desired: req.DesiredHash}, nil
}

// RecordObserved writes applied ownership from an authoritative native read
// after the caller verifies the projection and, for an interrupted creation,
// attributes the native incarnation to this controller.
func (j *Journal) RecordObserved(ctx context.Context, req Request, marker Marker, observed Live) error {
	if req.Action == Delete || !observed.Present || marker != observed.Marker ||
		marker.Controller != j.binding.Controller || marker.Source != j.binding.Source ||
		marker.Resource == uuid.Nil || marker.Desired != req.DesiredHash ||
		observed.Fingerprint != req.Postcondition ||
		!validNativeUUID(req.Key, observed.NativeUUID) || !validVolumeCreatedAt(req.Key, observed.VolumeCreatedAt) {
		return ErrOwnership
	}
	member := req.Member
	if req.Key.Kind == manifest.StorageVolumeKind {
		member = req.Key.Member
	}
	if observed.Member != member ||
		(j.enrollment != nil && req.Key.Kind == manifest.InstanceKind && observed.NativeUUID == "") ||
		(req.Live.NativeUUID != "" && req.Live.NativeUUID != observed.NativeUUID) ||
		(req.Live.VolumeCreatedAt != "" && req.Live.VolumeCreatedAt != observed.VolumeCreatedAt) {
		return ErrOwnership
	}
	fields, err := ownership.CanonicalFields(req.Key, req.OwnedFields)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.editEntry(ctx, req.Key, func(entry *Entry) error {
		resource, err := j.checkRequest(ctx, req, entry)
		if err != nil {
			return err
		}
		if resource != uuid.Nil && resource != marker.Resource {
			return ErrOwnership
		}
		baseImage := req.BaseImage
		retained := false
		if entry.Applied != nil {
			if req.Action != Rebuild && entry.Applied.BaseImage != "" {
				baseImage = entry.Applied.BaseImage
			}
			// Only resumption or a currently placed application can clear retention.
			retained = entry.Applied.Retained && req.RevokeBinding
		}
		entry.Applied = &Applied{
			Member: req.Member, VolumeCreatedAt: observed.VolumeCreatedAt,
			Revision: req.Revision, Marker: marker, NativeUUID: observed.NativeUUID,
			Postcondition: observed.Fingerprint, RootSource: req.RootSource, BaseImage: baseImage,
			OwnedFields: fields, Lifecycle: req.Lifecycle, Retained: retained,
		}
		return nil
	})
}

// checkRequest checks the same admission rules before the native action and
// before recording its readback. The journal mutex protects these checks.
func (j *Journal) checkRequest(ctx context.Context, req Request, entry *Entry) (uuid.UUID, error) {
	if !j.validOperationMember(req.Key, req.Member) || !validNativeUUID(req.Key, req.Live.NativeUUID) ||
		!validVolumeCreatedAt(req.Key, req.Live.VolumeCreatedAt) || !req.DesiredHash.valid() ||
		!req.Postcondition.valid() || !validLifecycle(req.Key, req.Lifecycle) ||
		!validInstanceDigest(req.Key, req.RootSource) ||
		!validInstanceDigest(req.Key, req.BaseImage) ||
		(req.PowerTarget != "" && (req.Action != Power || (req.PowerTarget != "Running" && req.PowerTarget != "Stopped"))) ||
		(req.RevokeBinding && (req.Key.Kind != manifest.InstanceKind || (req.Action != Update &&
			(req.Action != Power || req.PowerTarget != "Stopped")))) {
		return uuid.Nil, ErrUnsafe
	}
	if err := j.checkActive(ctx, req.Revision); err != nil {
		return uuid.Nil, err
	}
	if j.enrollment != nil {
		h, err := j.readHeader(ctx)
		if err != nil {
			return uuid.Nil, err
		}
		if err := j.checkOperationPlacement(h, req, entry); err != nil {
			return uuid.Nil, err
		}
	}
	if entry.Applied != nil && entry.Applied.Member != req.Member {
		return uuid.Nil, ErrOwnership
	}
	return j.canPrepare(req, entry.Applied)
}

func (j *Journal) canPrepare(req Request, applied *Applied) (uuid.UUID, error) {
	var zero uuid.UUID
	live := req.Live
	if live.Present != live.Fingerprint.valid() || (!live.Present && live != (Live{})) {
		return zero, ErrUnsafe
	}
	switch req.Action {
	case Create:
		if live.Present || applied != nil || req.ConfirmAdopt != "" {
			return zero, fmt.Errorf("%w: create over present=%t recorded=%t", ErrOwnership, live.Present, applied != nil)
		}
	case Adopt:
		if !live.Present || applied != nil ||
			(live.Marker != (Marker{}) && (live.Marker.Controller != j.binding.Controller || live.Marker.Source != j.binding.Source)) ||
			!req.AdoptionSubject.valid() || req.ConfirmAdopt != j.AdoptionConfirmation(req) {
			return zero, fmt.Errorf("%w: adoption of present=%t recorded=%t is not confirmed", ErrOwnership, live.Present, applied != nil)
		}
	case Delete:
		if !live.Present || applied == nil || live.Marker != applied.Marker ||
			req.DesiredHash != applied.Marker.Desired || !deletableIncarnation(req.Key, applied, live) ||
			req.Lifecycle != applied.Lifecycle || applied.RootSource != req.RootSource {
			return zero, fmt.Errorf("%w: delete does not match the recorded incarnation", ErrOwnership)
		}
		return applied.Marker.Resource, nil
	case Update, Power, Rebuild:
		if !live.Present || applied == nil || live.Marker != applied.Marker || req.ConfirmAdopt != "" ||
			(applied.NativeUUID != "" && applied.NativeUUID != live.NativeUUID) ||
			(applied.VolumeCreatedAt != "" && applied.VolumeCreatedAt != live.VolumeCreatedAt) {
			return zero, fmt.Errorf("%w: %s of present=%t recorded=%t markerEqual=%t uuidEqual=%t", ErrOwnership, req.Action,
				live.Present, applied != nil, applied != nil && live.Marker == applied.Marker,
				applied != nil && (applied.NativeUUID == "" || applied.NativeUUID == live.NativeUUID))
		}
		if req.Lifecycle != applied.Lifecycle || (req.Action != Rebuild && req.RootSource != applied.RootSource) ||
			(req.Action == Rebuild && (applied.Lifecycle != Disposable || !req.RebuildSubject.valid() || req.ConfirmRebuild != RebuildConfirmation(req))) ||
			(req.Action == Power && req.Key.Kind != manifest.InstanceKind) {
			return zero, ErrUnsafe
		}
		return applied.Marker.Resource, nil
	default:
		return zero, ErrUnsafe
	}
	return zero, nil
}

func validInstanceDigest(key manifest.Identity, digest Digest) bool {
	return digest == "" || (key.Kind == manifest.InstanceKind && digest.valid())
}

func validLifecycle(key manifest.Identity, class Lifecycle) bool {
	return class == Persistent || (class == Disposable && key.Kind == manifest.InstanceKind)
}

// deletableClass reports the lifecycle class whose objects a removal may
// delete: Disposable instances, and persistent custom volumes.
func deletableClass(key manifest.Identity, class Lifecycle) bool {
	return (key.Kind == manifest.InstanceKind && class == Disposable) ||
		(key.Kind == manifest.StorageVolumeKind && class == Persistent)
}

// deletableIncarnation requires the identity recorded at creation. An instance
// is named by its native UUID, a volume by the creation time Incus reports.
func deletableIncarnation(key manifest.Identity, applied *Applied, live Live) bool {
	if !deletableClass(key, applied.Lifecycle) {
		return false
	}
	if key.Kind == manifest.InstanceKind {
		return live.NativeUUID != "" && live.NativeUUID == applied.NativeUUID
	}
	return applied.VolumeCreatedAt != "" && live.VolumeCreatedAt == applied.VolumeCreatedAt
}

// WithActiveRevision prevents revision activation during a native submission.
func (j *Journal) WithActiveRevision(ctx context.Context, rev Revision, submit func() error) error {
	j.fence.RLock()
	defer j.fence.RUnlock()
	active, err := j.Active(ctx)
	if err != nil {
		return err
	}
	if active != rev || rev.Generation == 0 {
		return ErrStale
	}
	return submit()
}

// Retain records removal from the active desired snapshot without changing the
// Incus object, its marker, or the ownership needed for a future reappearance.
func (j *Journal) Retain(ctx context.Context, key manifest.Identity, revision Revision, marker Marker) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.editEntry(ctx, key, func(entry *Entry) error {
		if err := j.checkActive(ctx, revision); err != nil {
			return err
		}
		if entry.Applied == nil || entry.Applied.Marker != marker {
			return ErrOwnership
		}
		entry.Applied.Retained = true
		return nil
	})
}

func (j *Journal) editEntry(ctx context.Context, key manifest.Identity, edit func(*Entry) error) error {
	id, err := j.entryKeyID(key)
	if err != nil {
		return err
	}
	return j.modify(ctx, newDocument(id, document{Entry: &Entry{Key: key}}), func(doc *document) error {
		if doc.Entry == nil || doc.Entry.Key != key {
			return ErrWrongJournal
		}
		return edit(doc.Entry)
	})
}

package journal

import (
	"context"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// Binding returns the durable controller/server/source identity for this journal.
func (j *Journal) Binding() Binding { return j.binding }

// RecoverApplied rebuilds Applied ownership for a live marked resource without
// recording a pending operation or mutating Incus. The caller must recheck
// recovery plan preconditions and supply the approved ownership projection.
// The live marker's resource ID is preserved.
func (j *Journal) RecoverApplied(ctx context.Context, key manifest.Identity, rev Revision, live Live,
	owned []ownership.Field, postcondition, rootSource Digest, lifecycle Lifecycle,
) error {
	if !key.IsNativeResource() || !j.validOperationMember(key, key.Member) || !validNativeUUID(key, live.NativeUUID) ||
		!live.Present || live.Fingerprint.valid() != live.Present || !postcondition.valid() ||
		(rootSource != "" && (key.Kind != manifest.InstanceKind || !rootSource.valid())) ||
		!validLifecycle(key, lifecycle) || lifecycle != Persistent {
		return ErrUnsafe
	}
	fields, err := ownership.CanonicalFields(key, owned)
	if err != nil {
		return err
	}
	marker := live.Marker
	if marker.Controller != j.binding.Controller || marker.Source != j.binding.Source ||
		marker.Resource == uuid.Nil || !marker.Desired.valid() {
		return ErrOwnership
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return ErrUnavailable
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	if err := j.checkActive(ctx, rev); err != nil {
		return err
	}
	return j.editEntry(ctx, key, func(entry *Entry) error {
		if entry.Pending != nil {
			return ErrPending
		}
		if entry.Applied != nil {
			if entry.Applied.Marker == marker &&
				entry.Applied.NativeUUID == live.NativeUUID &&
				entry.Applied.Lifecycle == lifecycle &&
				entry.Applied.RootSource == rootSource &&
				entry.Applied.Postcondition == postcondition &&
				fieldsEqual(entry.Applied.OwnedFields, fields) {
				return nil
			}
			return ErrOwnership
		}
		entry.Applied = &Applied{
			Member:        key.Member,
			NativeUUID:    live.NativeUUID,
			ID:            id,
			Revision:      rev,
			Marker:        marker,
			Postcondition: postcondition,
			RootSource:    rootSource,
			OwnedFields:   fields,
			Lifecycle:     lifecycle,
		}
		return nil
	})
}

func fieldsEqual(a, b []ownership.Field) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

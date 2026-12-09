package reconcile

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// RecoveryClass classifies a Git-declared resource against live Incus markers
// during read-only journal recovery planning.
type RecoveryClass string

const (
	RecoveryRecoverable RecoveryClass = "recoverable"
	RecoveryDrifted     RecoveryClass = "drifted"
	RecoveryMissing     RecoveryClass = "missing"
	RecoveryForeign     RecoveryClass = "foreign"
	RecoveryMalformed   RecoveryClass = "malformed"
	RecoveryDuplicate   RecoveryClass = "duplicate_resource_id"
	RecoveryUnsupported RecoveryClass = "unsupported"
	RecoveryUnmarked    RecoveryClass = "unmarked"
)

// RecoveryItem is one planned journal reconstruction candidate. It never
// mutates Incus or the journal; OwnedFields come from the Git desired names
// projected onto the live object.
type RecoveryItem struct {
	Key         manifest.Identity
	Class       RecoveryClass
	Reason      string
	Marker      journal.Marker
	OwnedFields []ownership.Field
	DesiredHash journal.Digest
	LiveHash    journal.Digest
}

// JournalRecoveryPlan is the read-only recovery review for a verified revision.
type JournalRecoveryPlan struct {
	Revision    journal.Revision
	Items       []RecoveryItem
	Approval    journal.Digest
	Recoverable int
}

// PlanJournalRecoveryInstance classifies a marked live instance against Git.
// desiredHash is the digest of the accepted InstanceSpec; marker.Desired is
// prior desired evidence only and does not prove live configuration.
func PlanJournalRecoveryInstance(binding journal.Binding, key manifest.Identity, live *api.Instance, desired manifest.Instance, desiredHash journal.Digest) RecoveryItem {
	item := RecoveryItem{Key: key, DesiredHash: desiredHash}
	if live == nil {
		item.Class, item.Reason = RecoveryMissing, "native_instance_missing"
		return item
	}
	marker, err := journal.ReadMarker(live.Config)
	if err != nil {
		item.Class, item.Reason = RecoveryMalformed, "malformed_ownership_marker"
		return item
	}
	if marker == (journal.Marker{}) {
		item.Class, item.Reason = RecoveryUnmarked, "ownership_marker_absent"
		return item
	}
	item.Marker = marker
	if marker.Controller != binding.Controller || marker.Source != binding.Source {
		item.Class, item.Reason = RecoveryForeign, "foreign_or_mismatched_marker"
		return item
	}
	if live.Ephemeral || desired.Spec.RootLifecycle != "Persistent" ||
		live.Type != string(desired.Spec.Incus.Type) ||
		(desired.Spec.Incus.Architecture != nil && *desired.Spec.Incus.Architecture != live.Architecture) {
		item.Class, item.Reason = RecoveryUnsupported, "unsupported_lifecycle_or_identity"
		return item
	}
	fields := desired.Spec.Incus
	var devices api.DevicesMap
	if fields.Devices != nil {
		devices = *fields.Devices
	}
	var config api.ConfigMap
	if fields.Config != nil {
		config = *fields.Config
	}
	owned := createFields(config, devices, fields.Description != nil, fields.Profiles != nil)
	owned, err = ownership.CanonicalFields(key, owned)
	if err != nil {
		item.Class, item.Reason = RecoveryUnsupported, "invalid_owned_fields"
		return item
	}
	item.OwnedFields = owned
	desiredPut := api.InstancePut{Config: config, Devices: devices}
	if fields.Description != nil {
		desiredPut.Description = *fields.Description
	}
	if fields.Profiles != nil {
		desiredPut.Profiles = *fields.Profiles
	}
	want, err := ownership.InstanceProjection(desiredPut, owned)
	if err != nil {
		item.Class, item.Reason = RecoveryUnsupported, "desired_projection_unavailable"
		return item
	}
	got, err := ownership.InstanceProjection(live.Writable(), owned)
	if err != nil {
		item.Class, item.Reason = RecoveryUnsupported, "live_projection_unavailable"
		return item
	}
	item.LiveHash = journal.Hash(got)
	if marker.Desired != desiredHash {
		item.Class, item.Reason = RecoveryDrifted, "desired_hash_differs"
		return item
	}
	if !bytes.Equal(want, got) {
		item.Class, item.Reason = RecoveryDrifted, "managed_fields_differ"
		return item
	}
	item.Class = RecoveryRecoverable
	return item
}

// PlanJournalRecoveryVolume classifies a marked live custom volume against Git.
func PlanJournalRecoveryVolume(binding journal.Binding, key manifest.Identity, live *api.StorageVolume, desired manifest.StorageVolume, desiredHash journal.Digest) RecoveryItem {
	item := RecoveryItem{Key: key, DesiredHash: desiredHash}
	if live == nil {
		item.Class, item.Reason = RecoveryMissing, "native_volume_missing"
		return item
	}
	marker, err := journal.ReadMarker(live.Config)
	if err != nil {
		item.Class, item.Reason = RecoveryMalformed, "malformed_ownership_marker"
		return item
	}
	if marker == (journal.Marker{}) {
		item.Class, item.Reason = RecoveryUnmarked, "ownership_marker_absent"
		return item
	}
	item.Marker = marker
	if marker.Controller != binding.Controller || marker.Source != binding.Source {
		item.Class, item.Reason = RecoveryForeign, "foreign_or_mismatched_marker"
		return item
	}
	if live.Type != "custom" || live.ContentType != desired.Spec.Incus.ContentType {
		item.Class, item.Reason = RecoveryUnsupported, "unsupported_volume_identity"
		return item
	}
	var config api.ConfigMap
	if desired.Spec.Incus.Config != nil {
		config = *desired.Spec.Incus.Config
	}
	owned := createFields(config, nil, desired.Spec.Incus.Description != nil, false)
	owned, err = ownership.CanonicalFields(key, owned)
	if err != nil {
		item.Class, item.Reason = RecoveryUnsupported, "invalid_owned_fields"
		return item
	}
	item.OwnedFields = owned
	desiredPut := api.StorageVolumePut{Config: config}
	if desired.Spec.Incus.Description != nil {
		desiredPut.Description = *desired.Spec.Incus.Description
	}
	want, err := ownership.VolumeProjection(desiredPut, owned)
	if err != nil {
		item.Class, item.Reason = RecoveryUnsupported, "desired_projection_unavailable"
		return item
	}
	got, err := ownership.VolumeProjection(live.Writable(), owned)
	if err != nil {
		item.Class, item.Reason = RecoveryUnsupported, "live_projection_unavailable"
		return item
	}
	item.LiveHash = journal.Hash(got)
	if marker.Desired != desiredHash {
		item.Class, item.Reason = RecoveryDrifted, "desired_hash_differs"
		return item
	}
	if !bytes.Equal(want, got) {
		item.Class, item.Reason = RecoveryDrifted, "managed_fields_differ"
		return item
	}
	item.Class = RecoveryRecoverable
	return item
}

// FinalizeJournalRecoveryPlan sorts items, marks duplicate resource IDs, and
// computes a review digest over recoverable entries only.
func FinalizeJournalRecoveryPlan(binding journal.Binding, rev journal.Revision, items []RecoveryItem) JournalRecoveryPlan {
	plan := JournalRecoveryPlan{Revision: rev, Items: slices.Clone(items)}
	slices.SortFunc(plan.Items, func(a, b RecoveryItem) int {
		return cmp.Or(
			cmp.Compare(a.Key.Kind, b.Key.Kind),
			cmp.Compare(a.Key.Project, b.Key.Project),
			cmp.Compare(a.Key.Pool, b.Key.Pool),
			cmp.Compare(a.Key.Name, b.Key.Name),
			cmp.Compare(a.Key.Member, b.Key.Member),
		)
	})
	seen := map[uuid.UUID]int{}
	for i, item := range plan.Items {
		if item.Marker.Resource == uuid.Nil || !boundMarkerClass(item.Class) {
			continue
		}
		if prev, ok := seen[item.Marker.Resource]; ok {
			plan.Items[i].Class, plan.Items[i].Reason = RecoveryDuplicate, "duplicate_resource_id"
			if boundMarkerClass(plan.Items[prev].Class) {
				plan.Items[prev].Class, plan.Items[prev].Reason = RecoveryDuplicate, "duplicate_resource_id"
			}
			continue
		}
		seen[item.Marker.Resource] = i
	}
	var recoverable []RecoveryItem
	for _, item := range plan.Items {
		if item.Class == RecoveryRecoverable {
			recoverable = append(recoverable, item)
		}
	}
	plan.Recoverable = len(recoverable)
	plan.Approval = journalRecoveryApproval(binding, rev, recoverable)
	return plan
}

func boundMarkerClass(class RecoveryClass) bool {
	switch class {
	case RecoveryRecoverable, RecoveryDrifted, RecoveryUnsupported:
		return true
	default:
		return false
	}
}

func journalRecoveryApproval(binding journal.Binding, rev journal.Revision, items []RecoveryItem) journal.Digest {
	payload := fmt.Sprintf("journal-recovery-v1\n%s\n%s\n%s\n%s\n%d\n",
		binding.Controller, binding.Server, binding.Source, rev.Commit, rev.Generation)
	for _, item := range items {
		payload += fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			item.Key.Kind, item.Key.Project, item.Key.Pool, item.Key.Name, item.Key.Member,
			item.Marker.Resource, item.DesiredHash, item.LiveHash, fieldsDigest(item.OwnedFields))
	}
	return journal.Hash([]byte(payload))
}

func fieldsDigest(fields []ownership.Field) journal.Digest {
	ordered := slices.Clone(fields)
	slices.SortFunc(ordered, func(a, b ownership.Field) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
	})
	return journal.Hash([]byte(fmt.Sprintf("%v", ordered)))
}

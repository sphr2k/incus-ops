package reconcile

import (
	"bytes"
	"cmp"
	"context"
	"errors"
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

var ErrJournalRecoveryApproval = errors.New("explicit journal recovery approval required")
var ErrJournalRecoveryUnavailable = errors.New("journal recovery plan is no longer valid")

// RecoveryTarget is one Git-declared instance or volume considered for journal
// ownership recovery. The caller supplies objects from the accepted snapshot.
type RecoveryTarget struct {
	Key      manifest.Identity
	Instance *manifest.Instance
	Volume   *manifest.StorageVolume
}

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

// PlanJournalRecovery classifies all recovery targets against live markers for
// the journal binding. It never mutates Incus or the journal.
func (a *Applier) PlanJournalRecovery(ctx context.Context, targets []RecoveryTarget, rev journal.Revision) (JournalRecoveryPlan, error) {
	items := make([]RecoveryItem, 0, len(targets))
	for _, target := range targets {
		item, err := a.planJournalRecoveryTarget(ctx, target, rev)
		if err != nil {
			return JournalRecoveryPlan{}, err
		}
		items = append(items, item)
	}
	return FinalizeJournalRecoveryPlan(a.journal.Binding(), rev, items), nil
}

// ApplyJournalRecovery rechecks plan preconditions against live markers and,
// when approvals contain the plan digest, seeds Applied ownership for every
// recoverable item without mutating Incus. Drift, duplicates, or a digest
// mismatch reject the write.
func (a *Applier) ApplyJournalRecovery(ctx context.Context, targets []RecoveryTarget, rev journal.Revision, approvals []journal.Digest) (JournalRecoveryPlan, error) {
	plan, err := a.PlanJournalRecovery(ctx, targets, rev)
	if err != nil {
		return JournalRecoveryPlan{}, err
	}
	if plan.Approval == "" || !slices.Contains(approvals, plan.Approval) {
		return plan, ErrJournalRecoveryApproval
	}
	byKey := make(map[manifest.Identity]RecoveryTarget, len(targets))
	for _, target := range targets {
		byKey[target.Key] = target
	}
	for _, item := range plan.Items {
		if item.Class != RecoveryRecoverable {
			continue
		}
		target, ok := byKey[item.Key]
		if !ok {
			return JournalRecoveryPlan{}, ErrJournalRecoveryUnavailable
		}
		if err := a.recoverJournalItem(ctx, target, item, rev); err != nil {
			return JournalRecoveryPlan{}, err
		}
	}
	after, err := a.PlanJournalRecovery(ctx, targets, rev)
	if err != nil {
		return JournalRecoveryPlan{}, err
	}
	if after.Approval != plan.Approval {
		return after, ErrJournalRecoveryUnavailable
	}
	return plan, nil
}

func (a *Applier) planJournalRecoveryTarget(ctx context.Context, target RecoveryTarget, rev journal.Revision) (RecoveryItem, error) {
	key := target.Key
	if err := a.authorize(ctx, key, rev); err != nil {
		return RecoveryItem{}, err
	}
	live, err := a.read(ctx, key)
	if err != nil {
		return RecoveryItem{}, err
	}
	binding := a.journal.Binding()
	switch {
	case target.Instance != nil:
		desiredHash, err := digest(target.Instance.Spec)
		if err != nil {
			return RecoveryItem{}, err
		}
		return PlanJournalRecoveryInstance(binding, key, live.instance, *target.Instance, desiredHash), nil
	case target.Volume != nil:
		desiredHash, err := digest(target.Volume.Spec)
		if err != nil {
			return RecoveryItem{}, err
		}
		return PlanJournalRecoveryVolume(binding, key, live.volume, *target.Volume, desiredHash), nil
	default:
		return RecoveryItem{Key: key, Class: RecoveryUnsupported, Reason: "recovery_target_unavailable"}, nil
	}
}

func (a *Applier) recoverJournalItem(ctx context.Context, target RecoveryTarget, planned RecoveryItem, rev journal.Revision) error {
	current, err := a.planJournalRecoveryTarget(ctx, target, rev)
	if err != nil {
		return err
	}
	if current.Class != RecoveryRecoverable || current.Marker != planned.Marker ||
		current.DesiredHash != planned.DesiredHash || current.LiveHash != planned.LiveHash ||
		fieldsDigest(current.OwnedFields) != fieldsDigest(planned.OwnedFields) {
		return ErrJournalRecoveryUnavailable
	}
	entry, err := a.journal.Get(ctx, planned.Key)
	if err != nil {
		return err
	}
	if entry.Pending != nil {
		return journal.ErrPending
	}
	live, err := a.read(ctx, planned.Key)
	if err != nil {
		return err
	}
	if !live.present() || live.marker != planned.Marker {
		return ErrJournalRecoveryUnavailable
	}
	if entry.Applied != nil && entry.Applied.Marker == live.marker {
		return nil
	}
	rootSource, err := recoveryRootSource(target, live)
	if err != nil {
		return err
	}
	return a.journal.RecoverApplied(ctx, planned.Key, rev, live.live(), planned.OwnedFields, planned.LiveHash, rootSource, journal.Persistent)
}

func recoveryRootSource(target RecoveryTarget, live resourceState) (journal.Digest, error) {
	if target.Instance == nil || target.Instance.Spec.Incus.Source == nil {
		return "", nil
	}
	source := target.Instance.Spec.Incus.Source
	switch {
	case source.Protocol == "oci":
		// Match create/rebuild: seed RootSource from the immutable OCI declaration.
		payload, ok := target.Instance.Spec.Incus.CreatePayload(target.Key.Name)
		if !ok || !immutableImage(payload.Source) {
			return "", ErrJournalRecoveryUnavailable
		}
		return digest(source)
	case source.Protocol == "":
		if !hexDigest(source.Fingerprint) || live.instance == nil ||
			source.Fingerprint != live.instance.Config["volatile.base_image"] {
			return "", ErrJournalRecoveryUnavailable
		}
		return digest(source)
	default:
		return "", ErrJournalRecoveryUnavailable
	}
}

package journal

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// Prepare records an intent after planning from fresh native state. Prepare
// and Submit both fence stale revisions, and only Submit may cross into Incus.
func (j *Journal) Prepare(ctx context.Context, req Request) (Intent, error) {
	if !j.validOperationMember(req.Key, req.Member) || !validNativeUUID(req.Key, req.Live.NativeUUID) ||
		!validVolumeCreatedAt(req.Key, req.Live.VolumeCreatedAt) || !req.DesiredHash.valid() || !req.Postcondition.valid() || !validLifecycle(req.Key, req.Lifecycle) ||
		(req.RootSource != "" && (req.Key.Kind != manifest.InstanceKind || !req.RootSource.valid())) ||
		(req.PowerTarget != "" && (req.Action != Power || (req.PowerTarget != "Running" && req.PowerTarget != "Stopped"))) ||
		(req.RecoveryStop != nil && (req.PowerTarget != "Stopped" || req.RevokeBinding)) ||
		(req.RestartOnCrash != nil && (req.PowerTarget != "Running" || req.StartAt.IsZero())) ||
		(req.RevokeBinding && (req.Key.Kind != manifest.InstanceKind || (req.Action != Update &&
			(req.Action != Power || req.PowerTarget != "Stopped")))) ||
		!validImageEvidence(req.Key, req.Action, req.BaseImage, req.RebuildFrom) {
		return Intent{}, ErrUnsafe
	}
	fields, err := ownership.CanonicalFields(req.Key, req.OwnedFields)
	if err != nil {
		return Intent{}, err
	}
	actionID, err := uuid.NewRandom()
	if err != nil {
		return Intent{}, ErrUnavailable
	}
	var intent Intent
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return Intent{}, err
	}
	if err := j.checkActive(ctx, req.Revision); err != nil {
		return Intent{}, err
	}
	var h *header
	if j.enrollment != nil || req.Action == Delete || req.RecoveryStop != nil {
		h, err = j.readHeader(ctx)
		if err != nil {
			return Intent{}, err
		}
	}
	if req.Action == Delete {
		target, authorized := h.pruneTarget(req.Key)
		if !authorized || target.NativeUUID != req.Live.NativeUUID || target.Resource != req.Live.Marker.Resource {
			return Intent{}, ErrUnsafe
		}
	}
	err = j.editEntry(ctx, req.Key, func(entry *Entry) error {
		if j.enrollment != nil {
			if err := j.checkOperationPlacement(h, req, entry); err != nil {
				return err
			}
		}
		if entry.Pending != nil {
			return ErrPending
		}
		if req.OCIConfigRepair && (req.Action != Update || entry.RebuildCleanup == (RebuildCleanup{}) || req.RevokeBinding) {
			return ErrUnsafe
		}
		if entry.Applied != nil && entry.Applied.Member != req.Member {
			return ErrOwnership
		}
		resourceID, err := j.canPrepare(req, entry.Applied)
		if err != nil {
			return err
		}
		if req.RestartOnCrash != nil {
			if err := admitStart(entry, req.StartAt, *req.RestartOnCrash); err != nil {
				return err
			}
		}
		if recovery := req.RecoveryStop; recovery != nil {
			run := recovery.Run
			if err := checkRefreshBinding(h, req.Revision, recovery.Publication, run.BindingID); err != nil {
				return err
			}
			if entry.Launch == nil || entry.Launch.BindingID != run.BindingID ||
				entry.Applied == nil || entry.Applied.Retained || run.NativeUUID == "" ||
				entry.Applied.NativeUUID != run.NativeUUID || req.Live.NativeUUID != run.NativeUUID ||
				run.StartedAt.IsZero() {
				return ErrOwnership
			}
			if entry.SecretRecovery.Covers(run) {
				return ErrStale
			}
			entry.SecretRecovery = &run
		}
		intent = Intent{
			RecoveryStop: req.RecoveryStop != nil,
			Member:       req.Member, RevokeBinding: req.RevokeBinding,
			NativeUUID: req.Live.NativeUUID, VolumeCreatedAt: req.Live.VolumeCreatedAt, PowerTarget: req.PowerTarget,
			ID: actionID, Revision: req.Revision, Action: req.Action, Phase: Prepared,
			Marker: Marker{
				Controller: j.binding.Controller, Source: j.binding.Source,
				Resource: resourceID, Desired: req.DesiredHash,
			},
			Before: req.Live.Fingerprint, Postcondition: req.Postcondition, RootSource: req.RootSource,
			BaseImage: req.BaseImage, RebuildFrom: req.RebuildFrom, OCIConfigRepair: req.OCIConfigRepair, OwnedFields: fields, Lifecycle: req.Lifecycle,
		}
		entry.Pending = &intent
		return nil
	})
	if err != nil {
		return Intent{}, err
	}
	return intent, nil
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
			return zero, ErrOwnership
		}
	case Adopt:
		if !live.Present || applied != nil || live.Marker != (Marker{}) ||
			!req.AdoptionSubject.valid() || req.ConfirmAdopt != j.AdoptionConfirmation(req) {
			return zero, ErrOwnership
		}
	case Delete:
		if !live.Present || applied == nil || live.Marker != applied.Marker ||
			req.DesiredHash != applied.Marker.Desired || live.NativeUUID == "" || live.NativeUUID != applied.NativeUUID ||
			req.Lifecycle != Disposable || applied.Lifecycle != Disposable || applied.RootSource != req.RootSource {
			return zero, ErrOwnership
		}
		return applied.Marker.Resource, nil
	case Update, Power, Rebuild:
		if !live.Present || applied == nil || live.Marker != applied.Marker || req.ConfirmAdopt != "" ||
			(applied.NativeUUID != "" && applied.NativeUUID != live.NativeUUID) ||
			(applied.VolumeCreatedAt != "" && applied.VolumeCreatedAt != live.VolumeCreatedAt) {
			return zero, ErrOwnership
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
	id, err := uuid.NewRandom()
	if err != nil {
		return zero, ErrUnavailable
	}
	return id, nil
}

func validLifecycle(key manifest.Identity, class Lifecycle) bool {
	return class == Persistent || (class == Disposable && key.Kind == manifest.InstanceKind)
}

// Submit durably crosses into Submitting before invoking the native operation.
// The callback must use fresh native preconditions and honor ctx. A lost
// response or a restart in this phase requires recovery; Submit will refuse
// to call the callback again for that intent. Return ErrNotSubmitted only if
// the request was never sent or Incus conclusively rejected its admission.
func (j *Journal) Submit(ctx context.Context, key manifest.Identity, id uuid.UUID,
	call func(context.Context, Intent) (uuid.UUID, error),
) error {
	if call == nil {
		return ErrUnsafe
	}
	j.fence.RLock()
	defer j.fence.RUnlock()
	intent, err := j.beginSubmission(ctx, key, id)
	if err != nil {
		return err
	}
	defer func() {
		j.mu.Lock()
		delete(j.inFlight, id)
		j.mu.Unlock()
	}()

	operation, callErr := call(ctx, intent)
	rejected := operation == uuid.Nil && errors.Is(callErr, ErrNotSubmitted)
	j.mu.Lock()
	defer j.mu.Unlock()
	// A canceled network call still needs a durable outcome or an
	// uncertain intent for restart recovery.
	err = j.editEntry(context.WithoutCancel(ctx), key, func(entry *Entry) error {
		pending, err := matchIntent(entry, id, Submitting)
		if err != nil {
			return err
		}
		if rejected {
			clearRejectedIntent(entry, pending)
			return nil
		}
		pending.Operation = operation
		pending.Phase = Submitted
		if callErr != nil {
			pending.Phase = Uncertain
		}
		return nil
	})
	if rejected && err == nil {
		return ErrNotSubmitted
	}
	if err != nil || callErr != nil {
		// Native errors can contain resource configuration or credentials.
		return errors.Join(ErrUncertain, err)
	}
	return nil
}

// ConfirmRejected clears a known operation after an authoritative terminal
// rejection before effects and a fresh read of the unchanged precondition.
// A missing operation or an unchanged GET alone cannot establish rejection.
func (j *Journal) ConfirmRejected(ctx context.Context, key manifest.Identity, id, operation uuid.UUID, observedBefore Digest) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.inFlight[id] || operation == uuid.Nil {
		return ErrPending
	}
	return j.editEntry(ctx, key, func(entry *Entry) error {
		pending, err := matchIntent(entry, id, Submitted, Uncertain)
		if err != nil {
			return err
		}
		if pending.Operation != operation || pending.Before != observedBefore {
			return ErrUncertain
		}
		clearRejectedIntent(entry, pending)
		return nil
	})
}

// AbortUnappliedUpdate clears a pending Update intent that has no recorded
// native operation when a fresh authoritative read proves the live resource
// still carries the exact previous Applied marker and native identity.
func (j *Journal) AbortUnappliedUpdate(ctx context.Context, key manifest.Identity, id uuid.UUID, observed Marker, nativeUUID string) error {
	if !validNativeUUID(key, nativeUUID) {
		return ErrUnsafe
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.inFlight[id] {
		return ErrPending
	}
	return j.editEntry(ctx, key, func(entry *Entry) error {
		pending, err := matchIntent(entry, id, Submitting, Submitted, Uncertain)
		if err != nil {
			return err
		}
		if pending.Action != Update || pending.Operation != uuid.Nil || entry.Applied == nil {
			return ErrUncertain
		}
		applied := entry.Applied
		if observed != applied.Marker ||
			applied.Marker.Controller != pending.Marker.Controller ||
			applied.Marker.Source != pending.Marker.Source ||
			applied.Marker.Resource != pending.Marker.Resource ||
			applied.Marker.Desired == pending.Marker.Desired {
			return ErrUncertain
		}
		if (pending.NativeUUID != "" && pending.NativeUUID != nativeUUID) ||
			(applied.NativeUUID != "" && applied.NativeUUID != nativeUUID) {
			return ErrUncertain
		}
		entry.Pending = nil
		return nil
	})
}

func (j *Journal) beginSubmission(ctx context.Context, key manifest.Identity, id uuid.UUID) (Intent, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var intent Intent
	err := j.editEntry(ctx, key, func(entry *Entry) error {
		pending, err := matchIntent(entry, id, Prepared)
		if err != nil {
			return err
		}
		if err := j.checkActive(ctx, pending.Revision); err != nil {
			return err
		}
		if j.enrollment != nil {
			h, err := j.readHeader(ctx)
			if err != nil {
				return err
			}
			req := Request{Key: key, Member: pending.Member, RevokeBinding: pending.RevokeBinding, Live: Live{NativeUUID: pending.NativeUUID}}
			if err := j.checkOperationPlacement(h, req, entry); err != nil {
				return err
			}
		}
		pending.Phase = Submitting
		intent = *pending
		return nil
	})
	if err != nil {
		return Intent{}, err
	}
	j.inFlight[id] = true
	return intent, nil
}

// AbandonPrepared clears an intent that never crossed the submission boundary.
func (j *Journal) AbandonPrepared(ctx context.Context, key manifest.Identity, id uuid.UUID) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.editEntry(ctx, key, func(entry *Entry) error {
		pending, err := matchIntent(entry, id, Prepared)
		if err != nil {
			return err
		}
		clearRejectedIntent(entry, pending)
		return nil
	})
}

// Only definitive non-dispatch or rejection releases a recovery reservation.
func clearRejectedIntent(entry *Entry, pending *Intent) {
	if pending.RecoveryStop {
		entry.SecretRecovery = nil
	}
	entry.Pending = nil
}

// Verify records the exact native ownership marker and postcondition obtained
// from a fresh read. It can recover an intent with a lost operation ID.
func (j *Journal) Verify(ctx context.Context, key manifest.Identity, id uuid.UUID, marker Marker, observed Digest) error {
	return j.VerifyNative(ctx, key, id, marker, observed, "")
}

// VerifyNative binds the verified postcondition to the native instance UUID
// when Incus exposes it. Existing journal entries without a UUID remain valid.
func (j *Journal) VerifyNative(ctx context.Context, key manifest.Identity, id uuid.UUID, marker Marker, observed Digest, nativeUUID string) error {
	if j.enrollment != nil {
		return ErrUnsafe
	}
	return j.verifyNative(ctx, key, id, marker, observed, nativeUUID, "", "")
}

// VerifyNativeOnMember requires the enrollment returned by authoritative
// readback of the original member. A matching marker alone is insufficient.
func (j *Journal) VerifyNativeOnMember(ctx context.Context, key manifest.Identity, id uuid.UUID, marker Marker, observed Digest, nativeUUID, member string) error {
	if j.enrollment == nil || member == "" {
		return ErrUnsafe
	}
	return j.verifyNative(ctx, key, id, marker, observed, nativeUUID, member, "")
}

// VerifyVolume records the observed creation timestamp as a mismatch check
// for later reads of this same scoped name. It is not a native object ID.
func (j *Journal) VerifyVolume(ctx context.Context, key manifest.Identity, id uuid.UUID, marker Marker, observed Digest, createdAt, member string) error {
	if key.Kind != manifest.StorageVolumeKind || (j.enrollment != nil) != (member != "") {
		return ErrUnsafe
	}
	return j.verifyNative(ctx, key, id, marker, observed, "", member, createdAt)
}

func (j *Journal) verifyNative(ctx context.Context, key manifest.Identity, id uuid.UUID, marker Marker, observed Digest, nativeUUID, member, volumeCreatedAt string) error {
	if !validNativeUUID(key, nativeUUID) || !validVolumeCreatedAt(key, volumeCreatedAt) {
		return ErrUnsafe
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.inFlight[id] {
		return ErrPending
	}
	return j.editEntry(ctx, key, func(entry *Entry) error {
		pending, err := matchIntent(entry, id, Submitting, Submitted, Uncertain, Verified)
		if err != nil {
			return err
		}
		if j.enrollment != nil {
			expected := pending.Member
			if key.Kind == manifest.StorageVolumeKind {
				expected = key.Member
			}
			if expected != member || (key.Kind == manifest.InstanceKind && nativeUUID == "") {
				return ErrUncertain
			}
		}
		if pending.Action == Delete || pending.Marker != marker || pending.Postcondition != observed ||
			(pending.NativeUUID != "" && pending.NativeUUID != nativeUUID) ||
			(pending.VolumeCreatedAt != "" && pending.VolumeCreatedAt != volumeCreatedAt) ||
			(entry.Applied != nil && ((entry.Applied.NativeUUID != "" && entry.Applied.NativeUUID != nativeUUID) ||
				(entry.Applied.VolumeCreatedAt != "" && entry.Applied.VolumeCreatedAt != volumeCreatedAt))) {
			return ErrUncertain
		}
		pending.NativeUUID = nativeUUID
		pending.VolumeCreatedAt = volumeCreatedAt
		pending.Phase = Verified
		return nil
	})
}

// Commit atomically replaces applied ownership and clears the verified
// operation. A newer active Git revision can then compute its own plan.
func (j *Journal) Commit(ctx context.Context, key manifest.Identity, id uuid.UUID) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.editEntry(ctx, key, func(entry *Entry) error {
		if id != uuid.Nil && entry.Pending == nil && entry.Applied != nil && entry.Applied.ID == id {
			return nil
		}
		pending, err := matchIntent(entry, id, Verified)
		if err != nil {
			return err
		}
		if pending.Action == Rebuild {
			entry.RebuildCleanup = RebuildCleanup{}
			// A verified replacement may be started even if the old root opted out of crash recovery.
			recordPower(entry, false)
		} else if pending.PowerTarget != "" && !pending.RecoveryStop {
			recordPower(entry, pending.PowerTarget == "Running")
		}
		fields := pending.OwnedFields
		postcondition := pending.Postcondition
		if pending.OCIConfigRepair {
			// The additional fields verified this repair but remain native defaults.
			fields = entry.Applied.OwnedFields
			postcondition = entry.Applied.Postcondition
		}
		entry.Applied = &Applied{
			Member: pending.Member, VolumeCreatedAt: pending.VolumeCreatedAt,
			ID: pending.ID, Revision: pending.Revision, Marker: pending.Marker, NativeUUID: pending.NativeUUID,
			Postcondition: postcondition, RootSource: pending.RootSource, OwnedFields: fields,
			Lifecycle: pending.Lifecycle,
		}
		entry.Pending = nil
		return nil
	})
}

// SettleAbsent atomically archives a retired intent after authoritative
// absence and operation evidence. The active revision fences the caller's proof.
func (j *Journal) SettleAbsent(ctx context.Context, expected Entry, rev Revision, ack policy.Ack, maxAckAge time.Duration) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.checkActive(ctx, rev); err != nil {
		return err
	}
	before := expected.Pending
	if before == nil || before.Revision.Generation >= rev.Generation || j.inFlight[before.ID] {
		return ErrPending
	}
	return j.editEntry(ctx, expected.Key, func(entry *Entry) error {
		pending, err := matchIntent(entry, before.ID, Submitting, Submitted, Uncertain)
		if err != nil {
			return err
		}
		if pending.Revision != before.Revision || pending.Operation != before.Operation ||
			pending.Phase != before.Phase || pending.Marker != before.Marker {
			return ErrUncertain
		}
		if (entry.Launch == nil) != (expected.Launch == nil) {
			return ErrUncertain
		}
		if entry.Launch != nil {
			if *entry.Launch != *expected.Launch || entry.Launch.ResourceID != pending.Marker.Resource {
				return ErrOwnership
			}
			if err := j.checkRetiredLaunch(ctx, entry, rev, ack, maxAckAge); err != nil {
				return err
			}
		}
		entry.RetiredIntents = append(entry.RetiredIntents, RetiredIntent{
			Member:   pending.Member,
			IntentID: pending.ID, Operation: pending.Operation, Revision: pending.Revision,
			SettledAt: rev, Action: pending.Action, Phase: pending.Phase, Marker: pending.Marker,
		})
		if entry.Applied != nil {
			entry.Applied.Retained = true
		}
		entry.RebuildCleanup = RebuildCleanup{}
		entry.Pending = nil
		return nil
	})
}

// checkRetiredLaunch runs under the journal mutex, fencing policy rotation
// across settlement. The launch record and bound identity remain durable.
func (j *Journal) checkRetiredLaunch(ctx context.Context, entry *Entry, rev Revision, ack policy.Ack, maxAckAge time.Duration) error {
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	// Only the broker of the launch's own member can prove its revocation.
	current := h.policyOf(recordMember(entry))
	if current == nil || current.Source != rev || current.Revision.Generation < entry.Launch.Generation ||
		!ack.Current(current.Revision, time.Now(), maxAckAge) || slices.Contains(ack.Ready, entry.Launch.BindingID) {
		return ErrPending
	}
	snapshot, err := policy.DecodeBundle(current.Data)
	if err != nil || snapshot.Revision != current.Revision {
		return ErrWrongJournal
	}
	for _, binding := range snapshot.Bundle.Bindings {
		if policyTarget(binding) == entry.Key || binding.ID == entry.Launch.BindingID {
			return ErrPending
		}
	}
	return nil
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
		if entry.Pending != nil {
			return ErrPending
		}
		if entry.Applied == nil || entry.Applied.Marker != marker {
			return ErrOwnership
		}
		entry.Applied.Retained = true
		return nil
	})
}

// RecordPower records an already observed desired power state for the crash
// policy. A deliberate Stopped policy re-arms a later one-shot Running policy.
func (j *Journal) RecordPower(ctx context.Context, key manifest.Identity, rev Revision, marker Marker, running bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.checkActive(ctx, rev); err != nil {
		return err
	}
	return j.editEntry(ctx, key, func(entry *Entry) error {
		if entry.Pending != nil || entry.Applied == nil || entry.Applied.Marker != marker {
			return ErrOwnership
		}
		recordPower(entry, running)
		return nil
	})
}

func recordPower(entry *Entry, running bool) {
	entry.Started = running
	if !running {
		entry.LastStart = time.Time{}
		entry.StartAttempts = 0
	}
}

func admitStart(entry *Entry, now time.Time, restart bool) error {
	if entry.Started && !restart {
		return ErrRestartDisabled
	}
	since := now.Sub(entry.LastStart)
	if since >= 2*time.Minute {
		entry.StartAttempts = 0
	}
	if entry.StartAttempts > 0 {
		delay := min(60*time.Second, time.Second<<entry.StartAttempts)
		// If wall time moved backwards, resume with a bounded delay.
		if since < 0 {
			entry.LastStart = now
			return nil
		}
		if since < delay {
			return ErrRestartBackoff
		}
	}
	entry.StartAttempts = min(entry.StartAttempts+1, 6)
	entry.LastStart = now
	return nil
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

func matchIntent(entry *Entry, id uuid.UUID, phases ...Phase) (*Intent, error) {
	pending := entry.Pending
	if id != uuid.Nil && pending != nil && pending.ID == id {
		for _, phase := range phases {
			if pending.Phase == phase {
				return pending, nil
			}
		}
	}
	return nil, ErrTransition
}

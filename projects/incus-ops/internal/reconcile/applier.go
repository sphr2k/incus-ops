// Package reconcile applies native Incus plans through the operation journal.
package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

var (
	ErrGuard        = errors.New("mutation authority is unavailable")
	ErrRead         = errors.New("authoritative Incus read failed")
	ErrUnsupported  = errors.New("native change is unsupported under the active lifecycle policy")
	ErrImageChanged = errors.New("different root image requires an explicit lifecycle operation")
	ErrRecovery     = errors.New("native operation needs recovery")
	ErrStartExited  = errors.New("instance exited after confirmed start")
	ErrOperation    = errors.New("native operation ended without a confirmed effect")
)

// Guard verifies current source freshness, Incus coverage and dependency
// readiness. The applier calls it again immediately before native submission.
type Guard func(context.Context, manifest.Identity, journal.Revision) error

type Options struct {
	// AllowPower requires a trusted single-writer project. Incus 7.7
	// offers no conditional power endpoint.
	AllowPower       bool
	PrepareDisk      PrepareDisk
	PrivateOCI       PrivateOCI
	RemoveDiskWorker func(context.Context, manifest.ImageSpec)
	RebuildApprovals []journal.Digest
	Metrics          *telemetry.Reconcile
}

type Applier struct {
	// diskMu is shared by every per-instance copy made with WithLiveFiles.
	diskMu  *sync.Mutex
	native  *incusapi.Writer
	journal *journal.Journal
	guard   Guard
	options Options
	// liveFiles names the projected file devices declared Live for the
	// instance this applier is scoped to.
	liveFiles []string
	// member is the enrollment native is scoped to in cluster mode. It is
	// zero for a standalone applier.
	member           manifest.MemberEnrollment
	instanceCoverage func(context.Context) bool
	// pruneCheck is scoped to the boot override and stop during prune.
	pruneCheck func(context.Context, resourceState, journal.Entry) error
}

func New(native *incusapi.Writer, operations *journal.Journal, guard Guard, options Options) (*Applier, error) {
	if native == nil || operations == nil || guard == nil {
		return nil, ErrGuard
	}
	return &Applier{diskMu: new(sync.Mutex), native: native, journal: operations, guard: guard, options: options}, nil
}

// NewForMembers returns a cluster-mode applier without a writer. It
// authorizes nothing until OnMember binds it to one member, so a caller that
// does not route by member fails instead of writing to some member.
func NewForMembers(operations *journal.Journal, guard Guard, options Options) (*Applier, error) {
	if operations == nil || guard == nil {
		return nil, ErrGuard
	}
	return &Applier{diskMu: new(sync.Mutex), journal: operations, guard: guard, options: options}, nil
}

// OnMember returns a copy that writes through native, the writer scoped to
// member. Its instance operations record member as their originating
// enrollment, it accepts only local volume keys of member, and it verifies
// results against member alone.
func (a *Applier) OnMember(native *incusapi.Writer, member manifest.MemberEnrollment, coverage func(context.Context) bool) *Applier {
	scoped := *a
	scoped.native, scoped.member, scoped.instanceCoverage = native, member, coverage
	return &scoped
}

// ownsKey reports whether key is this applier's to write. A local volume key
// names its member, which must be this applier's; instance keys are
// project-wide and never carry one.
func (a *Applier) ownsKey(key manifest.Identity) bool {
	if key.Kind == manifest.StorageVolumeKind {
		return key.Member == a.memberID()
	}
	return key.Member == ""
}

// placedHere reports whether a declaration's placement is this applier's
// member. A standalone declaration has none; a cluster one always has one.
func (a *Applier) placedHere(placement *manifest.Placement) bool {
	if placement == nil {
		return a.member.ID == uuid.Nil
	}
	return a.member.ID != uuid.Nil && placement.Member == a.member.Name
}

// memberID is the enrollment operations record; empty when standalone.
func (a *Applier) memberID() string {
	if a.member.ID == uuid.Nil {
		return ""
	}
	return a.member.ID.String()
}

type resourceState struct {
	marker   journal.Marker
	etag     string
	instance *api.Instance
	volume   *api.StorageVolume
}

func (s resourceState) present() bool {
	return s.instance != nil || s.volume != nil
}

func (s resourceState) live() journal.Live {
	if !s.present() {
		return journal.Live{}
	}
	observed := s.etag
	if s.volume != nil {
		// Incus 7.7 omits the volume description from its ETag. Include it
		// in the local precondition and keep the original ETag for If-Match.
		observed += "\x00" + s.volume.Description
	}
	return journal.Live{Present: true, Marker: s.marker, Fingerprint: journal.Hash([]byte(observed)),
		NativeUUID: s.nativeUUID(), VolumeCreatedAt: volumeCreatedAt(s.volume)}
}

func (s resourceState) nativeUUID() string {
	if s.instance == nil {
		return ""
	}
	id, err := uuid.Parse(s.instance.Config["volatile.uuid"])
	if err != nil || id == uuid.Nil {
		return ""
	}
	return id.String()
}

type plan struct {
	request    journal.Request
	priorPower api.StatusCode
	preflight  func(context.Context) error
	check      func(resourceState) bool
	submit     func(context.Context, journal.Intent) (uuid.UUID, error)
}

func (a *Applier) read(ctx context.Context, key manifest.Identity) (resourceState, error) {
	var live resourceState
	var config api.ConfigMap
	var err error
	switch key.Kind {
	case manifest.InstanceKind:
		live.instance, live.etag, err = a.native.GetInstance(ctx, key.Name)
		if live.instance != nil {
			if live.instance.Name != key.Name || (live.instance.Project != "" && live.instance.Project != key.Project) {
				return resourceState{}, ErrRead
			}
			config = live.instance.Config
		}
	case manifest.StorageVolumeKind:
		if err := a.native.CheckVolumeProject(ctx); err != nil {
			return resourceState{}, ErrRead
		}
		live.volume, live.etag, err = a.native.GetCustomVolume(ctx, key.Pool, key.Name)
		if live.volume != nil {
			if live.volume.Name != key.Name || live.volume.Type != "custom" ||
				(live.volume.Project != "" && live.volume.Project != key.Project) {
				return resourceState{}, ErrRead
			}
			config = live.volume.Config
		}
	}
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return resourceState{}, nil
	}
	if err != nil || !live.present() || !incusapi.ExactETag(live.etag) {
		return resourceState{}, ErrRead
	}
	live.marker, err = journal.ReadMarker(config)
	return live, err
}

func (a *Applier) authorize(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	if a.native == nil || !key.IsNativeResource() || key.Project != a.native.Project() || !a.ownsKey(key) {
		return ErrGuard
	}
	if err := a.guard(ctx, key, rev); err != nil {
		return err
	}
	active, err := a.journal.Active(ctx)
	if err != nil {
		return err
	}
	if active != rev || rev.Generation == 0 {
		return journal.ErrStale
	}
	return nil
}

// Recover settles a previously submitted operation from journal and native
// evidence. It does not submit a mutation or require admission to a new grant.
func (a *Applier) Recover(ctx context.Context, key manifest.Identity, rev journal.Revision) (journal.Entry, error) {
	if err := a.authorize(ctx, key, rev); err != nil {
		return journal.Entry{}, err
	}
	entry, err := a.journal.Get(ctx, key)
	if err != nil || entry.Pending == nil {
		return entry, err
	}
	if err := a.recoverPending(ctx, entry); err != nil {
		return journal.Entry{}, err
	}
	return a.journal.Get(ctx, key)
}

func (a *Applier) entryAndRead(ctx context.Context, key manifest.Identity, rev journal.Revision) (journal.Entry, resourceState, error) {
	entry, err := a.Recover(ctx, key, rev)
	if err != nil {
		return journal.Entry{}, resourceState{}, err
	}
	live, err := a.read(ctx, key)
	if err != nil {
		return journal.Entry{}, resourceState{}, err
	}
	if entry.Applied == nil {
		if live.present() {
			return journal.Entry{}, resourceState{}, journal.ErrOwnership
		}
	} else if !live.present() || entry.Applied.Marker != live.marker || !matchesVolumeTime(entry.Applied, live) ||
		(entry.Applied.NativeUUID != "" && entry.Applied.NativeUUID != live.nativeUUID()) {
		return journal.Entry{}, resourceState{}, journal.ErrOwnership
	}
	return entry, live, nil
}

func (a *Applier) execute(ctx context.Context, p plan) (result error) {
	if a.options.Metrics != nil {
		started := time.Now()
		defer func() { a.options.Metrics.Operation(started, result == nil) }()
	}
	r := p.request
	if r.Key.Kind == manifest.InstanceKind {
		// Instance keys are project-wide; the operation pins its member.
		r.Member = a.memberID()
	}
	r.Pruning = a.pruneCheck != nil && r.Action != journal.Delete
	intent, err := a.journal.Prepare(ctx, r)
	if err != nil {
		return err
	}
	var rejection error
	err = a.journal.Submit(ctx, r.Key, intent.ID, func(ctx context.Context, persisted journal.Intent) (uuid.UUID, error) {
		if err := a.authorize(ctx, r.Key, r.Revision); err != nil {
			rejection = err
			return uuid.Nil, journal.ErrNotSubmitted
		}
		live, err := a.read(ctx, r.Key)
		if err != nil {
			rejection = err
			return uuid.Nil, journal.ErrNotSubmitted
		}
		// Native conditional updates also check their ETag on the server.
		// For power this is the last identity check before submission.
		if live.live() != r.Live || (r.Action == journal.Power &&
			(live.instance == nil || live.instance.Ephemeral || live.instance.StatusCode != p.priorPower)) || (p.check != nil && !p.check(live)) {
			rejection = journal.ErrStale
			return uuid.Nil, journal.ErrNotSubmitted
		}
		switch {
		case r.Action == journal.Create:
			rejection = a.checkCreateInventory(ctx, r.Key)
		case live.volume != nil:
			rejection = a.checkVolumeInventory(ctx, r.Key, live)
		}
		if rejection != nil {
			return uuid.Nil, journal.ErrNotSubmitted
		}
		if r.Pruning {
			entry, err := a.journal.Get(ctx, r.Key)
			if err == nil {
				err = a.pruneCheck(ctx, live, entry)
			}
			if err == nil && r.Action == journal.Power && !nativeBootDisabled(live.instance) {
				err = ErrUnsupported
			}
			if err != nil {
				rejection = err
				return uuid.Nil, journal.ErrNotSubmitted
			}
		}
		if err := a.guard(ctx, r.Key, r.Revision); err != nil {
			rejection = err
			return uuid.Nil, journal.ErrNotSubmitted
		}
		if p.preflight != nil {
			if err := p.preflight(ctx); err != nil {
				rejection = err
				return uuid.Nil, journal.ErrNotSubmitted
			}
		}
		op, err := p.submit(ctx, persisted)
		if op == uuid.Nil {
			switch {
			case errors.Is(err, incusapi.ErrNotDispatched):
				rejection = ErrRead
			case errors.Is(err, incusapi.ErrUnsafeMutation):
				rejection = ErrUnsupported
			case api.StatusErrorCheck(err, http.StatusPreconditionFailed):
				rejection = journal.ErrStale
			case r.Action == journal.Update && api.StatusErrorCheck(err, http.StatusBadRequest, http.StatusForbidden, http.StatusUnprocessableEntity):
				rejection = ErrUnsupported
			}
			if rejection != nil {
				return uuid.Nil, journal.ErrNotSubmitted
			}
		}
		return op, err
	})
	if errors.Is(err, journal.ErrNotSubmitted) && rejection != nil {
		return rejection
	}
	if err != nil {
		return err
	}
	entry, err := a.journal.Get(ctx, r.Key)
	if err != nil {
		return err
	}
	if entry.Pending == nil || entry.Pending.ID != intent.ID {
		return journal.ErrTransition
	}
	return a.recoverPending(ctx, entry)
}

func (a *Applier) recoverPending(ctx context.Context, entry journal.Entry) error {
	pending := entry.Pending
	switch pending.Phase {
	case journal.Prepared:
		if err := a.journal.AbandonPrepared(ctx, entry.Key, pending.ID); err != nil {
			return err
		}
		return nil
	case journal.Verified:
		return a.journal.Commit(ctx, entry.Key, pending.ID)
	}
	if pending.Action == journal.Delete {
		if pending.Member != a.memberID() || a.native.CheckPruneMember(ctx, a.member.ID) != nil {
			return pendingRecovery(pending, "native_member_unverified", ErrRecovery)
		}
		return a.recoverPruned(ctx, entry)
	}
	confirmed := false
	if pending.Operation != uuid.Nil {
		var err error
		confirmed, err = a.waitOperation(ctx, pending.Operation)
		if errors.Is(err, ErrOperation) {
			if pending.PowerTarget == "Running" {
				live, readErr := a.read(ctx, entry.Key)
				if readErr == nil && live.instance != nil && live.instance.StatusCode == api.Stopped &&
					live.marker == pending.Marker && live.live().Fingerprint == pending.Before {
					if err := a.journal.ConfirmRejected(ctx, entry.Key, pending.ID, pending.Operation, pending.Before); err == nil {
						return ErrOperation
					}
				}
			}
			return pendingRecovery(pending, "native_operation_failed", err)
		}
		if err != nil {
			return pendingRecovery(pending, "native_operation_unavailable", err)
		}
	}
	if pending.Action == journal.Rebuild && !confirmed {
		if pending.BaseImage != "" && pending.BaseImage == pending.RebuildFrom {
			return pendingRecovery(pending, "native_postcondition_mismatch", ErrRecovery)
		}
		if !a.native.NoActiveProjectOperations(ctx) {
			return pendingRecovery(pending, "native_operation_unavailable", ErrRecovery)
		}
	}
	live, err := a.read(ctx, entry.Key)
	if err != nil {
		return pendingRecovery(pending, "native_read_failed", errors.Join(ErrRecovery, err))
	}
	if !live.present() {
		return pendingRecovery(pending, "native_resource_missing", ErrRecovery)
	}
	if !matchesVolumeTime(entry.Applied, live) ||
		(pending.VolumeCreatedAt != "" && pending.VolumeCreatedAt != volumeCreatedAt(live.volume)) ||
		(pending.NativeUUID != "" && pending.NativeUUID != live.nativeUUID()) ||
		(entry.Applied != nil && entry.Applied.NativeUUID != "" && entry.Applied.NativeUUID != live.nativeUUID()) {
		return pendingRecovery(pending, "native_identity_mismatch", ErrRecovery)
	}
	if live.marker != pending.Marker {
		if pending.Action == journal.Update && pending.Operation == uuid.Nil &&
			entry.Applied != nil && live.marker == entry.Applied.Marker &&
			entry.Applied.Marker.Controller == pending.Marker.Controller &&
			entry.Applied.Marker.Source == pending.Marker.Source &&
			entry.Applied.Marker.Resource == pending.Marker.Resource {
			if !a.native.NoActiveProjectOperations(ctx) {
				return pendingRecovery(pending, "native_operation_unavailable", ErrRecovery)
			}
			// Re-read after proving no project operations are active so an
			// operation that completed concurrently cannot be misclassified.
			recheck, err := a.read(ctx, entry.Key)
			if err != nil {
				return pendingRecovery(pending, "native_read_failed", errors.Join(ErrRecovery, err))
			}
			if !recheck.present() {
				return pendingRecovery(pending, "native_resource_missing", ErrRecovery)
			}
			if !matchesVolumeTime(entry.Applied, recheck) ||
				(pending.VolumeCreatedAt != "" && pending.VolumeCreatedAt != volumeCreatedAt(recheck.volume)) ||
				(pending.NativeUUID != "" && pending.NativeUUID != recheck.nativeUUID()) ||
				(entry.Applied.NativeUUID != "" && entry.Applied.NativeUUID != recheck.nativeUUID()) {
				return pendingRecovery(pending, "native_identity_mismatch", ErrRecovery)
			}
			if recheck.marker == entry.Applied.Marker {
				return a.journal.AbortUnappliedUpdate(ctx, entry.Key, pending.ID, recheck.marker, recheck.nativeUUID())
			}
			if recheck.marker != pending.Marker {
				return pendingRecovery(pending, "native_identity_mismatch", ErrRecovery)
			}
			live = recheck
		} else {
			return pendingRecovery(pending, "native_identity_mismatch", ErrRecovery)
		}
	}
	if pending.BaseImage != "" && (live.instance == nil ||
		live.instance.Config["volatile.base_image"] != string(pending.BaseImage)) {
		return pendingRecovery(pending, "native_postcondition_mismatch", ErrRecovery)
	}
	fields := ownership.ProjectionFields(appliedFields(entry), pending.OwnedFields)
	actual, err := live.project(fields, pending.Action)
	if err == nil && actual != pending.Postcondition && pending.Action == journal.Power && live.instance != nil {
		// The full projection still verifies intents written by earlier versions.
		actual, err = powerProjection(live.instance, fields, live.instance.StatusCode)
	}
	// A confirmed native start can complete before the OCI process exits.
	// Verify the same owned configuration with the operation's proven power
	// state. An expired or missing operation cannot establish that fact.
	exited := confirmed && pending.PowerTarget == "Running" && live.instance != nil && live.instance.StatusCode == api.Stopped
	if exited {
		actual, err = powerProjection(live.instance, fields, api.Running)
	}
	if err != nil || actual != pending.Postcondition {
		return pendingRecovery(pending, "native_postcondition_mismatch", ErrRecovery)
	}
	if live.volume != nil {
		if err := a.checkVolumeInventory(ctx, entry.Key, live); err != nil {
			return pendingRecovery(pending, "native_identity_mismatch", err)
		}
	}
	if err := a.verifyNative(ctx, entry.Key, pending.ID, live, actual); err != nil {
		return err
	}
	if err := a.journal.Commit(ctx, entry.Key, pending.ID); err != nil {
		return err
	}
	if exited {
		return ErrStartExited
	}
	return nil
}

// verifyNative records the verified postcondition. In cluster mode the
// readback came from this applier's member, which the journal requires to be
// the operation's originating member.
func (a *Applier) verifyNative(ctx context.Context, key manifest.Identity, id uuid.UUID, live resourceState, actual journal.Digest) error {
	if live.volume != nil {
		return a.journal.VerifyVolume(ctx, key, id, live.marker, actual, volumeCreatedAt(live.volume), a.memberID())
	}
	if member := a.memberID(); member != "" {
		return a.journal.VerifyNativeOnMember(ctx, key, id, live.marker, actual, live.nativeUUID(), member)
	}
	return a.journal.VerifyNative(ctx, key, id, live.marker, actual, live.nativeUUID())
}

func (a *Applier) waitOperation(ctx context.Context, id uuid.UUID) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	op, err := a.native.WaitOperation(ctx, id)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		// Incus expires operation records. Recovery requires the exact
		// live marker and expected postcondition in that case.
		return false, nil
	}
	if err != nil {
		return false, errors.Join(ErrRecovery, ctx.Err())
	}
	if op.StatusCode != api.Success {
		return false, ErrOperation
	}
	return true, nil
}

func appliedFields(entry journal.Entry) []ownership.Field {
	if entry.Applied == nil {
		return nil
	}
	return entry.Applied.OwnedFields
}

func digest(value any) (journal.Digest, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return journal.Hash(raw), nil
}

// Retain records removal from the accepted desired snapshot without changing
// the Incus object. The caller verifies the object is absent from that revision.
func (a *Applier) Retain(ctx context.Context, key manifest.Identity, rev journal.Revision) error {
	entry, live, err := a.entryAndRead(ctx, key, rev)
	if errors.Is(err, journal.ErrOwnership) && key.Kind == manifest.InstanceKind {
		if err := a.authorize(ctx, key, rev); err != nil {
			return err
		}
		// Retirement does not rename the instance. Its original identity
		// remains recoverable if the declaration returns.
		entry, err = a.journal.Get(ctx, key)
		if err != nil {
			return err
		}
		if entry.Pending != nil || entry.Applied == nil || entry.Applied.Member != a.memberID() {
			return journal.ErrOwnership
		}
		items, err := a.native.ListIdentityInstances(ctx)
		if err != nil {
			return errors.Join(ErrRead, err)
		}
		name, err := matchInstance(items, *entry.Applied)
		if err != nil || name == "" || name == key.Name {
			return journal.ErrOwnership
		}
		keyAtNativeName := key
		keyAtNativeName.Name = name
		live, err = a.read(ctx, keyAtNativeName)
		if err != nil {
			return err
		}
		if live.marker != entry.Applied.Marker || live.nativeUUID() != entry.Applied.NativeUUID {
			return journal.ErrOwnership
		}
	}
	if err != nil {
		return err
	}
	if entry.Applied == nil {
		return journal.ErrOwnership
	}
	return a.journal.Retain(ctx, key, rev, live.marker)
}

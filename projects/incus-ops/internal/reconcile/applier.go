// Package reconcile reconciles resources against current Incus observations.
package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
	"github.com/sphr2k/incus-ops/internal/redact"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

var (
	ErrGuard        = errors.New("mutation authority is unavailable")
	ErrRead         = errors.New("authoritative Incus read failed")
	ErrUnsupported  = errors.New("native change is unsupported under the active lifecycle policy")
	ErrImageChanged = errors.New("different root image requires an explicit lifecycle operation")
	ErrRecovery     = errors.New("native effect is not yet confirmed")
	ErrStartExited  = errors.New("instance exited after confirmed start")
	ErrOperation    = errors.New("native operation ended without a confirmed effect")
)

// StartExitedError is returned when an instance transitions to Stopped
// immediately after a confirmed start. ConsoleTail holds a bounded, redacted
// tail of the instance console log when available.
type StartExitedError struct {
	ConsoleTail string
}

func (e *StartExitedError) Error() string {
	if e.ConsoleTail != "" {
		return fmt.Sprintf("%s: %s", ErrStartExited, e.ConsoleTail)
	}
	return ErrStartExited.Error()
}

func (e *StartExitedError) Unwrap() error { return ErrStartExited }

// SubmitError is a native request that Incus refused (Class ErrUnsupported)
// or that failed without a confirmed effect (Class ErrRecovery). Cause is the
// redacted, single-line Incus error. It names devices and config keys and
// never carries file content, which no native request contains.
type SubmitError struct {
	Class  error
	Action journal.Action
	Cause  string
}

func (e *SubmitError) Error() string {
	return fmt.Sprintf("%v: %s: %s", e.Class, e.Action, e.Cause)
}

func (e *SubmitError) Unwrap() error { return e.Class }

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
	member manifest.MemberEnrollment
	// stops is shared by every copy made with OnMember.
	stops *stopLedger
}

// stopLedger remembers, in process memory only, which instance incarnation
// had a clean stop end without an effect. A reconciler restart forgets it, so
// the first stop after a restart is clean again.
type stopLedger struct {
	mu     sync.Mutex
	failed map[manifest.Identity]journal.Marker
}

// failedStop reports whether the clean stop of key's incarnation marker ended
// without an effect and no power change has succeeded since.
func (s *stopLedger) failedStop(key manifest.Identity, marker journal.Marker) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	recorded, ok := s.failed[key]
	return ok && recorded == marker
}

// noteStop records the outcome of a power change. A stop that ended without an
// effect is remembered, including a forced one, so the next pass forces again.
// A successful power change forgets the record. Any other error leaves it as it was.
func (s *stopLedger) noteStop(key manifest.Identity, marker journal.Marker, stop bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case err == nil:
		delete(s.failed, key)
	case stop && errors.Is(err, ErrOperation):
		s.failed[key] = marker
	}
}

// forget drops the record once the instance is observed in the requested
// power state, so the next stop starts with a clean request again.
func (s *stopLedger) forget(key manifest.Identity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.failed, key)
}

func newStopLedger() *stopLedger {
	return &stopLedger{failed: make(map[manifest.Identity]journal.Marker)}
}

func New(native *incusapi.Writer, operations *journal.Journal, guard Guard, options Options) (*Applier, error) {
	if native == nil || operations == nil || guard == nil {
		return nil, ErrGuard
	}
	return &Applier{diskMu: new(sync.Mutex), native: native, journal: operations, guard: guard, options: options,
		stops: newStopLedger()}, nil
}

// NewForMembers returns a cluster-mode applier without a writer. It
// authorizes nothing until OnMember binds it to one member, so a caller that
// does not route by member fails instead of writing to some member.
func NewForMembers(operations *journal.Journal, guard Guard, options Options) (*Applier, error) {
	if operations == nil || guard == nil {
		return nil, ErrGuard
	}
	return &Applier{diskMu: new(sync.Mutex), journal: operations, guard: guard, options: options,
		stops: newStopLedger()}, nil
}

// OnMember returns a copy that writes through native, the writer scoped to
// member. Its instance operations record member as their originating
// enrollment, it accepts only local volume keys of member, and it verifies
// results against member alone.
func (a *Applier) OnMember(native *incusapi.Writer, member manifest.MemberEnrollment) *Applier {
	scoped := *a
	scoped.native, scoped.member = native, member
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
	submit     func(context.Context, journal.Marker) (uuid.UUID, error)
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

func (a *Applier) entryAndRead(ctx context.Context, key manifest.Identity, rev journal.Revision) (journal.Entry, resourceState, error) {
	if err := a.authorize(ctx, key, rev); err != nil {
		return journal.Entry{}, resourceState{}, err
	}
	entry, err := a.journal.Get(ctx, key)
	if err != nil {
		return journal.Entry{}, resourceState{}, err
	}
	live, err := a.read(ctx, key)
	if err != nil {
		return journal.Entry{}, resourceState{}, err
	}
	if entry.Applied == nil {
		if live.present() {
			return entry, live, journal.ErrOwnership
		}
	} else if !live.present() || entry.Applied.Marker != live.marker || !matchesVolumeTime(entry.Applied, live) ||
		(entry.Applied.NativeUUID != "" && entry.Applied.NativeUUID != live.nativeUUID()) {
		return entry, live, journal.ErrOwnership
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
	marker, err := a.journal.NextMarker(ctx, r)
	if err != nil {
		return err
	}
	entry, err := a.journal.Get(ctx, r.Key)
	if err != nil {
		return err
	}
	var op uuid.UUID
	err = a.journal.WithActiveRevision(ctx, r.Revision, func() error {
		live, err := a.read(ctx, r.Key)
		if err != nil {
			return err
		}
		switch {
		case r.Action == journal.Create:
			err = a.checkCreateInventory(ctx, r.Key)
		case live.volume != nil:
			err = a.checkVolumeInventory(ctx, r.Key, live)
		}
		if err != nil {
			return err
		}
		if err := a.guard(ctx, r.Key, r.Revision); err != nil {
			return err
		}
		if p.preflight != nil {
			if err := p.preflight(ctx); err != nil {
				return err
			}
		}
		// A grant check may block. Power and rebuild use name-based
		// endpoints, so verify their subject after the last callback.
		if r.Action == journal.Power || r.Action == journal.Rebuild {
			live, err = a.read(ctx, r.Key)
			if err != nil {
				return err
			}
		}
		if live.live() != r.Live || (r.Action == journal.Power &&
			(live.instance == nil || live.instance.Ephemeral || live.instance.StatusCode != p.priorPower)) || (p.check != nil && !p.check(live)) {
			return journal.ErrStale
		}
		op, err = p.submit(ctx, marker)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, incusapi.ErrNotDispatched):
			return errors.Join(ErrRead, err)
		case errors.Is(err, incusapi.ErrUnsafeMutation):
			return &SubmitError{Class: ErrUnsupported, Action: r.Action, Cause: redact.Detail(err)}
		case api.StatusErrorCheck(err, http.StatusPreconditionFailed):
			return journal.ErrStale
		case api.StatusErrorCheck(err, http.StatusBadRequest, http.StatusForbidden, http.StatusUnprocessableEntity):
			return &SubmitError{Class: ErrUnsupported, Action: r.Action, Cause: redact.Detail(err)}
		default:
			return &SubmitError{Class: ErrRecovery, Action: r.Action, Cause: redact.Detail(err)}
		}
	})
	if err != nil {
		return err
	}
	confirmed := false
	if op != uuid.Nil {
		confirmed, err = a.waitOperation(ctx, op)
		if err != nil {
			return err
		}
	}
	// The operation ID is useful only for this call. The native observation
	// determines the result, including after a lost response.
	current, readErr := a.read(ctx, r.Key)
	if readErr != nil {
		return readErr
	}
	if r.Action == journal.Delete {
		if current.present() || !a.workloadIdentityAbsent(ctx, r.Key, entry) {
			return ErrRecovery
		}
		return a.journal.CommitPruned(ctx, r.Key, r.Revision, marker)
	}
	if !current.present() || current.marker != marker || !matchesVolumeTime(entry.Applied, current) ||
		(r.Live.VolumeCreatedAt != "" && current.live().VolumeCreatedAt != r.Live.VolumeCreatedAt) ||
		(r.Live.NativeUUID != "" && current.nativeUUID() != r.Live.NativeUUID) {
		return ErrRecovery
	}
	if r.BaseImage != "" && (current.instance == nil || current.instance.Config["volatile.base_image"] != string(r.BaseImage)) {
		return ErrRecovery
	}
	if current.volume != nil {
		if err := a.checkVolumeInventory(ctx, r.Key, current); err != nil {
			return err
		}
	}
	fields := ownership.ProjectionFields(appliedFields(entry), r.OwnedFields)
	actual, err := current.project(fields, r.Action)
	if r.Action == journal.Power && current.instance != nil {
		if confirmed && r.PowerTarget == "Running" && current.instance.StatusCode == api.Stopped {
			return &StartExitedError{ConsoleTail: a.consoleLogTail(ctx, r.Key.Name)}
		}
		actual, err = powerProjection(current.instance, fields, current.instance.StatusCode)
	}
	if err != nil || actual != r.Postcondition {
		return ErrRecovery
	}
	return a.recordObserved(ctx, r, current, actual)
}

func (a *Applier) recordObserved(ctx context.Context, req journal.Request, current resourceState, projection journal.Digest) error {
	observed := current.live()
	observed.Fingerprint, observed.Member = projection, a.memberID()
	if current.instance != nil {
		if base := current.instance.Config["volatile.base_image"]; hexDigest(base) && req.BaseImage == "" {
			req.BaseImage = journal.Digest(base)
		}
	}
	return a.journal.RecordObserved(ctx, req, current.marker, observed)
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
	if err != nil {
		return err
	}
	if entry.Applied == nil {
		return journal.ErrOwnership
	}
	return a.journal.Retain(ctx, key, rev, live.marker)
}


const (
	maxConsoleTailLines = 5
	maxConsoleTailBytes = 400
)

func (a *Applier) consoleLogTail(ctx context.Context, name string) string {
	if a == nil || a.native == nil || name == "" {
		return ""
	}
	raw, err := a.native.ReadInstanceConsoleLog(ctx, name, 256*1024)
	if err != nil || len(raw) == 0 {
		return ""
	}
	return formatConsoleTail(raw)
}

func formatConsoleTail(raw []byte) string {
	lines := strings.Split(string(raw), "\n")
	nonEmpty := make([]string, 0, len(lines))
	for _, line := range lines {
		cleaned := strings.Map(func(r rune) rune {
			if r == '\r' || r == '\t' {
				return ' '
			}
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, line)
		cleaned = strings.TrimSpace(cleaned)
		if cleaned != "" {
			nonEmpty = append(nonEmpty, cleaned)
		}
	}
	if len(nonEmpty) == 0 {
		return ""
	}
	if len(nonEmpty) > maxConsoleTailLines {
		nonEmpty = nonEmpty[len(nonEmpty)-maxConsoleTailLines:]
	}
	text := redact.Text(strings.Join(nonEmpty, " | "))
	if len(text) <= maxConsoleTailBytes {
		return text
	}
	const ellipsis = "…"
	start := len(text) - (maxConsoleTailBytes - len(ellipsis))
	for start < len(text) && (text[start]&0xC0) == 0x80 {
		start++
	}
	return ellipsis + text[start:]
}

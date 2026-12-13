// Package journal stores the facts required to recover native Incus operations.
// The store is private to the reconciler and contains no native API payloads.
package journal

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

type Binding struct {
	Controller uuid.UUID
	Server     uuid.UUID
	Source     uuid.UUID
}

type Revision struct {
	Commit     string
	Generation uint64
}

type Digest string

func Hash(data []byte) Digest {
	sum := sha256.Sum256(data)
	return Digest(hex.EncodeToString(sum[:]))
}

var (
	commitPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
	digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func (digest Digest) valid() bool { return digestPattern.MatchString(string(digest)) }

func ParseDigest(value string) (Digest, error) {
	digest := Digest(value)
	if !digest.valid() {
		return "", errors.New("expected a lowercase SHA-256 digest")
	}
	return digest, nil
}

type Action string

const (
	Create  Action = "create"
	Update  Action = "update"
	Adopt   Action = "adopt"
	Power   Action = "power"
	Rebuild Action = "rebuild"
	Delete  Action = "delete"
)

type Phase string

const (
	Prepared   Phase = "prepared"
	Submitting Phase = "submitting"
	Submitted  Phase = "submitted"
	Uncertain  Phase = "uncertain"
	Verified   Phase = "verified"
)

type Lifecycle string

const (
	Persistent Lifecycle = "persistent"
	Disposable Lifecycle = "disposable"
)

type Marker struct {
	Controller uuid.UUID
	Source     uuid.UUID
	Resource   uuid.UUID
	Desired    Digest
}

const markerPrefix = "user.incus-ops."

// ReadMarker distinguishes unmanaged objects from malformed or partial markers.
func ReadMarker(config map[string]string) (Marker, error) {
	var present bool
	for key := range config {
		if strings.HasPrefix(key, markerPrefix) {
			present = true
			break
		}
	}
	if !present {
		return Marker{}, nil
	}
	controller, errOwner := uuid.Parse(config[markerPrefix+"owner"])
	source, errSource := uuid.Parse(config[markerPrefix+"source"])
	object, errObject := uuid.Parse(config[markerPrefix+"resource-id"])
	desired := Digest(config[markerPrefix+"desired-hash"])
	if errOwner != nil || errSource != nil || errObject != nil ||
		controller == uuid.Nil || source == uuid.Nil || object == uuid.Nil || !desired.valid() {
		return Marker{}, ErrOwnership
	}
	return Marker{controller, source, object, desired}, nil
}

// Values returns the native protected config fields used to mark an object.
func (m Marker) Values() map[string]string {
	return map[string]string{
		markerPrefix + "owner":        m.Controller.String(),
		markerPrefix + "source":       m.Source.String(),
		markerPrefix + "resource-id":  m.Resource.String(),
		markerPrefix + "desired-hash": string(m.Desired),
	}
}

// Live must come from an authoritative read in the effective project. The
// fingerprint covers the native identity and concurrency preconditions.
type Live struct {
	VolumeCreatedAt string
	NativeUUID      string
	Present         bool
	Marker          Marker
	Fingerprint     Digest
}

type Request struct {
	// Pruning permits the boot override or stop of an authorized prune target.
	Pruning bool
	// RevokeBinding permits a stop or launch cleanup on the last recorded
	// member of a removed instance, while its launch record still exists.
	RevokeBinding   bool
	Member          string `json:",omitempty"`
	RestartOnCrash  *bool
	StartAt         time.Time
	PowerTarget     string
	Key             manifest.Identity
	Revision        Revision
	Action          Action
	Live            Live
	ConfirmAdopt    Digest
	AdoptionSubject Digest
	ConfirmRebuild  Digest
	RebuildSubject  Digest
	DesiredHash     Digest
	Postcondition   Digest
	RootSource      Digest
	BaseImage       Digest
	RebuildFrom     Digest
	OCIConfigRepair bool
	OwnedFields     []ownership.Field
	Lifecycle       Lifecycle
}

// RebuildConfirmation identifies the exact reviewed disposable-root plan.
// The caller obtains independent approval before supplying the confirmation.
func RebuildConfirmation(req Request) Digest {
	return Hash([]byte(fmt.Sprintf("rebuild-v2\n%s\n%d\n%s\n%s\n%s\n%s\n%s",
		req.Revision.Commit, req.Revision.Generation, req.Live.Marker.Resource,
		req.RebuildSubject, req.DesiredHash, req.RootSource, req.Postcondition)))
}

// AdoptionConfirmation binds the approval to this journal, native object and
// accepted Git plan, without exposing the native configuration or ETag.
func (j *Journal) AdoptionConfirmation(req Request) Digest {
	return Hash([]byte(fmt.Sprintf("adopt-v1\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%d\n%s\n%s\n%s\n%s",
		j.binding.Controller, j.binding.Server, j.binding.Source,
		req.Key.Kind, req.Key.Project, req.Key.Pool, req.Key.Name,
		req.Revision.Commit, req.Revision.Generation, req.Live.Fingerprint, req.AdoptionSubject, req.DesiredHash, req.Postcondition)))
}

// Intent identifies the persisted operation and its expected result. The
// fingerprint and postcondition are digests, never full native API payloads.
type Intent struct {
	Pruning         bool   `json:",omitempty"`
	DeletionPolicy  string `json:",omitempty"`
	VolumeCreatedAt string `json:",omitempty"`
	RevokeBinding   bool   `json:",omitempty"`
	Member          string `json:",omitempty"`
	NativeUUID      string `json:",omitempty"`
	PowerTarget     string `json:",omitempty"`
	ID              uuid.UUID
	Revision        Revision
	Action          Action
	Phase           Phase
	Operation       uuid.UUID
	Marker          Marker
	Before          Digest
	Postcondition   Digest
	RootSource      Digest
	BaseImage       Digest `json:",omitempty"`
	RebuildFrom     Digest `json:",omitempty"`
	OCIConfigRepair bool   `json:",omitempty"`
	OwnedFields     []ownership.Field
	Lifecycle       Lifecycle
}

// RetainsResource reports whether an in-place operation keeps the same
// managed resource. Its caller still has to verify live ownership.
func (intent Intent) RetainsResource(resource uuid.UUID) bool {
	return resource != uuid.Nil && intent.Marker.Resource == resource &&
		(intent.Action == Update || intent.Action == Power || intent.Action == Rebuild)
}

type Applied struct {
	DeletionPolicy  string `json:",omitempty"`
	VolumeCreatedAt string `json:",omitempty"`
	Member          string `json:",omitempty"`
	NativeUUID      string `json:",omitempty"`
	ID              uuid.UUID
	Revision        Revision
	Marker          Marker
	Postcondition   Digest
	RootSource      Digest
	OwnedFields     []ownership.Field
	Lifecycle       Lifecycle
	Retained        bool
}

// RetiredIntent records that the resource was absent after the operation
// became inactive, without asserting whether the original mutation succeeded.
type RetiredIntent struct {
	Member    string `json:",omitempty"`
	IntentID  uuid.UUID
	Operation uuid.UUID
	Revision  Revision
	SettledAt Revision
	Action    Action
	Phase     Phase
	Marker    Marker
}

// RebuildCleanup identifies a replaced root whose OCI defaults still need readback.
type RebuildCleanup struct {
	Previous Digest
	Current  Digest
}

type Entry struct {
	RebuildCleanup         RebuildCleanup  `json:",omitzero"`
	RetiredIntents         []RetiredIntent `json:",omitempty"`
	StartAttempts          uint8           `json:",omitempty"`
	LastStart              time.Time       `json:",omitzero"`
	Started                bool            `json:",omitempty"`
	Key                    manifest.Identity
	Pending                *Intent                 `json:",omitempty"`
	Applied                *Applied                `json:",omitempty"`
	Launch                 *Launch                 `json:",omitempty"`
	CertificateApplication *CertificateRunEvidence `json:",omitempty"`
}

var (
	ErrRestartBackoff  = errors.New("instance start is in backoff")
	ErrRestartDisabled = errors.New("instance crash restart is disabled")
	ErrUnavailable     = errors.New("operation journal is unavailable")
	ErrWrongJournal    = errors.New("journal schema or identity does not match")
	ErrStale           = errors.New("revision is no longer active")
	ErrSnapshotShrink  = errors.New("candidate removes more than half of the accepted resources")
	ErrRegression      = errors.New("revision was already retired")
	ErrPending         = errors.New("an operation is pending recovery for this object")
	ErrOwnership       = errors.New("native ownership or adoption precondition does not match")
	ErrUnsafe          = errors.New("operation violates the object lifecycle or preconditions")
	ErrTransition      = errors.New("invalid or stale operation transition")
	ErrUncertain       = errors.New("native operation outcome is uncertain")
	// ErrNotSubmitted reports that the callback proved Incus never accepted
	// the mutation. Timeouts and other ambiguous failures use ordinary errors.
	ErrNotSubmitted = errors.New("native mutation was not submitted")
)

func keyID(key manifest.Identity) (string, error) {
	if !key.IsNativeResource() {
		return "", ErrUnsafe
	}
	base := string(key.Kind) + "/" + key.Project + "/" + key.Pool + "/" + key.Name
	if key.Member == "" {
		return base, nil
	}
	// The durable key uses the enrollment incarnation, not the mutable
	// member name from the manifest. Instance names remain project-wide.
	member, err := uuid.Parse(key.Member)
	if key.Kind != manifest.StorageVolumeKind || err != nil || member == uuid.Nil || member.String() != key.Member {
		return "", ErrUnsafe
	}
	return base + "/" + key.Member, nil
}

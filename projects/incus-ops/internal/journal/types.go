// Package journal stores the current reconciler facts.
// The store is private to the reconciler and contains no native API payloads.
package journal

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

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
// fingerprint covers native preconditions in Request.Live and the owned
// projection in a readback passed to RecordObserved.
type Live struct {
	Member          string
	VolumeCreatedAt string
	NativeUUID      string
	Present         bool
	Marker          Marker
	Fingerprint     Digest
}

type Request struct {
	// RevokeBinding permits a stop or launch cleanup on the last recorded
	// member of a removed instance, while its launch record still exists.
	RevokeBinding   bool
	Member          string `json:",omitempty"`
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

type Applied struct {
	BaseImage       Digest `json:",omitempty"`
	VolumeCreatedAt string `json:",omitempty"`
	Member          string `json:",omitempty"`
	NativeUUID      string `json:",omitempty"`
	Revision        Revision
	Marker          Marker
	Postcondition   Digest
	RootSource      Digest
	OwnedFields     []ownership.Field
	Lifecycle       Lifecycle
	Retained        bool
}

type Entry struct {
	Key                    manifest.Identity
	Applied                *Applied                `json:",omitempty"`
	Launch                 *Launch                 `json:",omitempty"`
	CertificateApplication *CertificateRunEvidence `json:",omitempty"`
}

var (
	ErrUnavailable    = errors.New("reconciler state is unavailable")
	ErrWrongJournal   = errors.New("journal schema or identity does not match")
	ErrStale          = errors.New("revision is no longer active")
	ErrSnapshotShrink = errors.New("candidate removes more than half of the accepted resources")
	ErrRegression     = errors.New("revision was already retired")
	ErrPending        = errors.New("broker revocation has not been confirmed")
	ErrOwnership      = errors.New("native ownership or adoption precondition does not match")
	ErrUnsafe         = errors.New("operation violates the object lifecycle or preconditions")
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

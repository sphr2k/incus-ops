package journal

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"errors"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// ErrPlacementTransition reports a snapshot that moves an owned instance or
// local volume to another member in place, which no activation accepts.
var ErrPlacementTransition = errors.New("cluster placement cannot change in place")

// CheckClusterPlacement checks a candidate against the durable predecessor,
// even with a cold Git cache. It is a preflight, not authorization to write:
// activation must still fence against expected and check native ownership.
func (j *Journal) CheckClusterPlacement(ctx context.Context, expected Revision, next manifest.Set, members []string) error {
	revision, data, err := j.ActiveSnapshot(ctx)
	if err != nil {
		return err
	}
	return checkClusterPlacement(revision, expected, data, next, members)
}

func checkClusterPlacement(revision, expected Revision, data []byte, next manifest.Set, members []string) error {
	if revision != expected {
		return ErrStale
	}
	if _, err := manifest.EncodeClusterSnapshot(next, members); err != nil {
		return errors.Join(ErrUnsafe, err)
	}
	if revision == (Revision{}) && len(data) == 0 {
		return nil
	}
	previous, err := manifest.DecodeClusterSnapshot(data, members)
	if err != nil {
		return errors.Join(ErrWrongJournal, err)
	}
	if err := manifest.CheckPlacementTransition(previous, next); err != nil {
		return errors.Join(ErrPlacementTransition, err)
	}
	return nil
}

// InitializeCluster creates an empty journal bound to an exact enrollment.
// This does not migrate a standalone journal or attest live membership.
func InitializeCluster(ctx context.Context, path string, binding Binding, members []manifest.MemberEnrollment) (*Journal, error) {
	return openCluster(ctx, path, binding, members, true)
}

// OpenCluster requires the same member incarnations that initialized the journal.
func OpenCluster(ctx context.Context, path string, binding Binding, members []manifest.MemberEnrollment) (*Journal, error) {
	return openCluster(ctx, path, binding, members, false)
}

func openCluster(ctx context.Context, path string, binding Binding, members []manifest.MemberEnrollment, create bool) (*Journal, error) {
	if _, err := manifest.NewEnrollmentIndex(members); err != nil {
		return nil, errors.Join(ErrUnsafe, err)
	}
	enrollment := make(map[string]uuid.UUID, len(members))
	for _, member := range members {
		enrollment[member.Name] = member.ID
	}
	return openJournal(ctx, path, binding, create, enrollment)
}

func (j *Journal) memberNames() []string { return slices.Sorted(maps.Keys(j.enrollment)) }

// DecodeSnapshot validates stored bytes under this journal’s enrollment.
func (j *Journal) DecodeSnapshot(data []byte) (manifest.Set, error) {
	if j.enrollment == nil {
		return manifest.DecodeSnapshot(data)
	}
	return manifest.DecodeClusterSnapshot(data, j.memberNames())
}

func (j *Journal) checkSnapshotActivation(h *header, previous Revision, commit string, count int, bindings []manifest.Identity, data json.RawMessage, included bool) error {
	if err := checkActivation(h, previous, commit, count, bindings, data, included); err != nil {
		return err
	}
	if j.enrollment == nil {
		return nil
	}
	next, err := j.DecodeSnapshot(data)
	if err != nil {
		return ErrUnsafe
	}
	return checkClusterPlacement(h.Active, previous, h.Snapshot, next, j.memberNames())
}

// entryKeyID also checks the journal's enrollment boundary. A syntactically
// valid key alone is not permission to read or create a durable entry.
func (j *Journal) entryKeyID(key manifest.Identity) (string, error) {
	id, err := keyID(key)
	if err != nil || key.Kind != manifest.StorageVolumeKind {
		return id, err
	}
	if j.enrollment == nil && key.Member == "" {
		return id, nil
	}
	if member, err := uuid.Parse(key.Member); err == nil {
		for _, enrolled := range j.enrollment {
			if enrolled == member {
				return id, nil
			}
		}
	}
	return "", ErrUnsafe
}

// Instance keys remain project-wide; cluster instance operations carry their
// member separately. Local volumes already carry it in the durable key.
func (j *Journal) validOperationMember(key manifest.Identity, member string) bool {
	if j.enrollment == nil || key.Kind != manifest.InstanceKind {
		return member == ""
	}
	for _, id := range j.enrollment {
		if id.String() == member {
			return true
		}
	}
	return false
}

// checkOperationPlacement runs under the journal lock after the revision
// fence. Enrollment alone does not authorize operations on a member.
func (j *Journal) checkOperationPlacement(h *header, req Request, entry *Entry) error {
	if req.Pruning || req.Action == Delete {
		target, authorized := j.pruneTarget(h, *entry)
		if authorized && entry.Applied.Member == req.Member &&
			target.NativeUUID == req.Live.NativeUUID && target.Resource == req.Live.Marker.Resource {
			return nil
		}
		return ErrUnsafe
	}
	set, err := j.DecodeSnapshot(h.Snapshot)
	if err != nil {
		return errors.Join(ErrWrongJournal, err)
	}
	switch req.Key.Kind {
	case manifest.InstanceKind:
		for _, instance := range set.Instances {
			if instance.Metadata.Project != req.Key.Project || instance.Metadata.Name != req.Key.Name {
				continue
			}
			if j.enrollment[instance.Spec.Placement.Member].String() == req.Member {
				return nil
			}
			return ErrUnsafe
		}
		if req.RevokeBinding && entry.Launch != nil && entry.Applied != nil &&
			!entry.Applied.Retained && entry.Applied.Member == req.Member &&
			entry.Applied.NativeUUID != "" && entry.Applied.NativeUUID == req.Live.NativeUUID {
			return nil
		}
	case manifest.StorageVolumeKind:
		for _, volume := range set.StorageVolumes {
			if volume.Metadata.Project == req.Key.Project && volume.Metadata.Name == req.Key.Name && volume.Spec.Pool == req.Key.Pool && j.enrollment[volume.Spec.Placement.Member].String() == req.Key.Member {
				return nil
			}
		}
	}
	return ErrUnsafe
}

// EnrolledMember resolves a durable operation's member ID against the exact
// enrollment this journal opened with. It does not attest live membership.
func (j *Journal) EnrolledMember(id uuid.UUID) (manifest.MemberEnrollment, bool) {
	if id != uuid.Nil {
		for name, enrolled := range j.enrollment {
			if id == enrolled {
				return manifest.MemberEnrollment{Name: name, ID: id}, true
			}
		}
	}
	return manifest.MemberEnrollment{}, false
}

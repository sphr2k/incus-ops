package journal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// Suffixes of the files written next to the journal by a member removal. The
// backup suffix ends in the removed member names.
const (
	memberRemovalTemp   = ".member-removal"
	memberRemovalBackup = ".before-remove-"
)

// CheckRemoveMember plans the removal of the members named in removed from
// this open cluster journal and writes nothing. The active handoff runs it
// before it stops the roles. A member may leave only when nothing is placed
// on it or recorded for it, and the candidate next encodes under the members
// that remain.
func (j *Journal) CheckRemoveMember(ctx context.Context, previous Revision, removed []string, next manifest.Set) error {
	if j.enrollment == nil {
		return ErrUnsafe
	}
	h, entries, err := j.export(ctx)
	if err != nil {
		return err
	}
	if h.Active != previous {
		return ErrStale
	}
	_, err = planMemberRemoval(h, entries, j.enrollment, removed, next)
	return err
}

// RemoveMember applies a member removal to the journal at path, when the
// enrollment the runtime starts with is the stored one without some of its
// members and their IDs match. The journal is rewritten under the remaining
// enrollment and replaces the original by an atomic rename; the original is
// kept beside it. Any other enrollment difference is left for OpenOrMigrateCluster
// to refuse. It returns the removed member names, or nothing when there is
// no removal to apply.
func RemoveMember(ctx context.Context, path string, binding Binding, members []manifest.MemberEnrollment, next manifest.Set) ([]string, error) {
	raw, err := readRawHeader(ctx, path)
	if err != nil {
		return nil, err
	}
	removed, ok := removedEnrollments(raw.Enrollment, members)
	if !ok {
		return nil, nil
	}
	stored := make([]manifest.MemberEnrollment, 0, len(raw.Enrollment))
	for name, id := range raw.Enrollment {
		stored = append(stored, manifest.MemberEnrollment{Name: name, ID: id})
	}
	slices.SortFunc(stored, func(a, b manifest.MemberEnrollment) int { return strings.Compare(a.Name, b.Name) })
	source, err := OpenCluster(ctx, path, binding, stored)
	if err != nil {
		return nil, err
	}
	defer func() { _ = source.Close() }()
	hdr, entries, err := source.export(ctx)
	if err != nil {
		return nil, err
	}
	remaining, err := planMemberRemoval(hdr, entries, raw.Enrollment, removed, next)
	if err != nil {
		return nil, err
	}
	temp := path + memberRemovalTemp
	if err := os.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, ioError("remove the leftover member removal journal", err)
	}
	if err := writeClusterJournal(ctx, temp, binding, remaining, hdr, entries); err != nil {
		_ = os.Remove(temp)
		return nil, err
	}
	if err := verifyClusterJournal(ctx, temp, binding, enrollmentList(remaining), hdr, entries); err != nil {
		_ = os.Remove(temp)
		return nil, err
	}
	if err := keepCopy(path, memberRemovalBackup+strings.Join(removed, "-")); err != nil {
		_ = os.Remove(temp)
		return nil, err
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return nil, ioError("replace the journal without the removed member", err)
	}
	return removed, syncDir(filepath.Dir(path))
}

// removedEnrollments returns the stored members that members omit. Every
// member of members must be stored under the same ID.
func removedEnrollments(stored map[string]uuid.UUID, members []manifest.MemberEnrollment) ([]string, bool) {
	if len(stored) == 0 || len(members) == 0 {
		return nil, false
	}
	for _, member := range members {
		if id, ok := stored[member.Name]; !ok || id != member.ID {
			return nil, false
		}
	}
	var removed []string
	for name := range stored {
		if !slices.ContainsFunc(members, func(m manifest.MemberEnrollment) bool { return m.Name == name }) {
			removed = append(removed, name)
		}
	}
	slices.Sort(removed)
	return removed, len(removed) > 0
}

// enrollmentList returns the enrollment sorted by member name.
func enrollmentList(enrollment map[string]uuid.UUID) []manifest.MemberEnrollment {
	out := make([]manifest.MemberEnrollment, 0, len(enrollment))
	for _, name := range slices.Sorted(maps.Keys(enrollment)) {
		out = append(out, manifest.MemberEnrollment{Name: name, ID: enrollment[name]})
	}
	return out
}

// planMemberRemoval checks the precondition of removing the members named in
// removed and rewrites the exported header without them. It writes nothing.
// The member is empty when neither the stored snapshot, nor next, places a
// resource on it, and no entry, launch, bound or refresh record refers to it.
// It returns the enrollment that remains.
func planMemberRemoval(h *header, entries []Entry, enrollment map[string]uuid.UUID, removed []string, next manifest.Set) (map[string]uuid.UUID, error) {
	if len(removed) == 0 {
		return nil, ErrUnsafe
	}
	remaining := maps.Clone(enrollment)
	stored := manifest.Set{}
	if len(h.Snapshot) != 0 {
		var err error
		if stored, err = manifest.DecodeClusterSnapshot(h.Snapshot, slices.Sorted(maps.Keys(enrollment))); err != nil {
			return nil, errors.Join(ErrWrongJournal, err)
		}
	}
	for _, name := range removed {
		id, ok := enrollment[name]
		if !ok {
			return nil, fmt.Errorf("%w: cluster member %s is not enrolled", ErrUnsafe, name)
		}
		if id == h.OriginalMember {
			return nil, fmt.Errorf("%w: the standalone member %s cannot be removed", ErrUnsafe, name)
		}
		if held := memberRecords(h, entries, name, id, stored, next); held != "" {
			return nil, fmt.Errorf("%w: cluster member %s still holds records: %s", ErrUnsafe, name, held)
		}
		delete(remaining, name)
	}
	names := slices.Sorted(maps.Keys(remaining))
	if _, err := manifest.EncodeClusterSnapshot(next, names); err != nil {
		return nil, errors.Join(ErrUnsafe, err)
	}
	for _, name := range removed {
		id := enrollment[name]
		delete(h.MemberPolicies, id)
		delete(h.BrokerPins, id)
	}
	h.Enrollment = remaining
	if len(h.Snapshot) != 0 {
		// A declaration of the cluster drops the removed members too.
		if cluster := stored.Cluster(); cluster != nil {
			cluster.Members = slices.DeleteFunc(cluster.Members, func(m manifest.ClusterMemberSpec) bool {
				_, kept := remaining[m.Name]
				return !kept
			})
		}
		data, err := manifest.EncodeClusterSnapshot(stored, names)
		if err != nil {
			return nil, errors.Join(ErrWrongJournal, err)
		}
		h.Snapshot = data
	}
	return remaining, nil
}

// memberRecords names what still refers to the member, by record kind, or
// returns an empty string. It reads the stored snapshot and the candidate for
// placements, every entry, and the member's broker policy and refresh claims.
func memberRecords(h *header, entries []Entry, name string, id uuid.UUID, sets ...manifest.Set) string {
	instances := make(map[string]bool)
	volumes := make(map[string]bool)
	launches := make(map[string]bool)
	bound := make(map[string]bool)
	refresh := make(map[string]bool)
	member := id.String()
	for _, set := range sets {
		for _, instance := range set.Instances {
			if p := instance.Spec.Placement; p != nil && p.Member == name {
				instances[instance.Metadata.Name] = true
			}
		}
		for _, volume := range set.StorageVolumes {
			if p := volume.Spec.Placement; p != nil && p.Member == name {
				volumes[volume.Metadata.Name] = true
			}
		}
	}
	for _, entry := range entries {
		applied := entry.Applied != nil && entry.Applied.Member == member
		switch entry.Key.Kind {
		case manifest.InstanceKind:
			if applied {
				instances[entry.Key.Name] = true
			}
			if applied && entry.Launch != nil {
				launches[entry.Key.Name] = true
			}
		case manifest.StorageVolumeKind:
			if applied || entry.Key.Member == member {
				volumes[entry.Key.Name] = true
			}
		}
	}
	if publication := h.MemberPolicies[id]; len(publication.Data) != 0 {
		if bundle, err := policy.DecodeBundle(publication.Data); err == nil {
			for _, grant := range bundle.Bundle.Bindings {
				key := policyTarget(grant)
				bound[key.Name] = true
				if _, ok := h.RefreshClaims[grant.ID]; ok {
					refresh[key.Name] = true
				}
			}
		}
	}
	var parts []string
	for _, kind := range []struct {
		name  string
		names map[string]bool
	}{{"instances", instances}, {"volumes", volumes}, {"launches", launches}, {"bound", bound}, {"refresh claims", refresh}} {
		if len(kind.names) != 0 {
			parts = append(parts, fmt.Sprintf("%s %v", kind.name, slices.Sorted(maps.Keys(kind.names))))
		}
	}
	return strings.Join(parts, ", ")
}

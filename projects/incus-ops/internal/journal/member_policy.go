package journal

import (
	"context"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func (j *Journal) lockMemberPolicy(member uuid.UUID) func() {
	value, _ := j.memberPolicyLocks.LoadOrStore(member, &sync.Mutex{})
	lock := value.(*sync.Mutex)
	lock.Lock()
	return lock.Unlock
}

// StageMemberPolicy records an exact publication before transport. Management
// grants are accepted only for the member that inherited a standalone broker.
func (j *Journal) StageMemberPolicy(ctx context.Context, member uuid.UUID, publication PolicyPublication) error {
	if _, ok := j.EnrolledMember(member); !ok {
		return ErrUnsafe
	}
	unlock := j.lockMemberPolicy(member)
	defer unlock()
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.modify(ctx, newDocument(headerID, document{}), func(d *document) error {
		h := d.Header
		if h == nil {
			return ErrWrongJournal
		}
		if publication.Source != h.Active {
			return ErrStale
		}
		snapshot, err := policy.DecodeBundle(publication.Data)
		if err != nil || snapshot.Revision != publication.Revision || !managementGrantsAllowed(h, member, snapshot) {
			return ErrUnsafe
		}
		// Ownership records outlive their declarations. A retained marker is
		// not evidence that the current snapshot still authorizes a grant.
		placed := make(map[manifest.Identity]bool)
		if len(snapshot.Bundle.Bindings) != 0 {
			if placed, err = j.placedOn(h, member); err != nil {
				return err
			}
		}
		for _, grant := range snapshot.Bundle.Bindings {
			key := policyTarget(grant)
			entry, err := j.readEntry(ctx, key)
			if err != nil {
				return err
			}
			if !placed[key] || !slices.Contains(h.Bound, key) || entry.Applied == nil || entry.Applied.Retained || entry.Applied.Member != member.String() || entry.Applied.Marker.Resource != grant.ResourceID {
				return ErrUnsafe
			}
		}
		if old, ok := h.MemberPolicies[member]; ok {
			if old.Revision.Epoch != publication.Revision.Epoch {
				return ErrPolicyEpoch
			}
			if old.Revision.Generation > publication.Revision.Generation || (old.Revision.Generation == publication.Revision.Generation && old.Revision != publication.Revision) {
				return ErrRegression
			}
		}
		if h.MemberPolicies == nil {
			h.MemberPolicies = make(map[uuid.UUID]PolicyPublication)
		}
		publication.Data = slices.Clone(publication.Data)
		h.MemberPolicies[member] = publication
		return j.validateMemberPolicies(h)
	})
}

// placedOn lists the instances the accepted snapshot places on member.
func (j *Journal) placedOn(h *header, member uuid.UUID) (map[manifest.Identity]bool, error) {
	set, err := j.DecodeSnapshot(h.Snapshot)
	if err != nil {
		return nil, ErrWrongJournal
	}
	placed := make(map[manifest.Identity]bool)
	for _, instance := range set.Instances {
		if j.enrollment[instance.Spec.Placement.Member] == member {
			placed[manifest.Identity{Kind: manifest.InstanceKind, Project: instance.Metadata.Project, Name: instance.Metadata.Name}] = true
		}
	}
	return placed, nil
}

func (j *Journal) MemberPolicy(ctx context.Context, member uuid.UUID) (PolicyPublication, error) {
	if _, ok := j.EnrolledMember(member); !ok {
		return PolicyPublication{}, ErrUnsafe
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return PolicyPublication{}, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return PolicyPublication{}, err
	}
	p := h.MemberPolicies[member]
	p.Data = slices.Clone(p.Data)
	return p, nil
}

func (j *Journal) validateMemberPolicies(h *header) error {
	epochs := make(map[uuid.UUID]bool)
	bindings := make(map[string]bool)
	targets := make(map[string]bool)
	for member, p := range h.MemberPolicies {
		if _, ok := j.EnrolledMember(member); !ok {
			return ErrWrongJournal
		}
		source := p.Source
		if source.Generation == 0 || source.Generation > h.Active.Generation {
			return ErrWrongJournal
		}
		commit := h.Active.Commit
		if source.Generation < h.Active.Generation {
			commit = h.Retired[source.Generation-1]
		}
		s, err := policy.DecodeBundle(p.Data)
		if source.Commit != commit || err != nil || s.Revision != p.Revision || epochs[p.Revision.Epoch] || !managementGrantsAllowed(h, member, s) {
			return ErrWrongJournal
		}
		epochs[p.Revision.Epoch] = true
		for _, grant := range s.Bundle.Bindings {
			key := policyTarget(grant)
			target := key.Project + "/" + key.Name
			if bindings[grant.ID] || targets[target] || !slices.Contains(h.Bound, key) {
				return ErrWrongJournal
			}
			bindings[grant.ID], targets[target] = true, true
		}
	}
	return nil
}

// managementGrantsAllowed keeps DNS and registry grants on the member that
// inherited the standalone broker. The reconciler resolves their material
// centrally; no other member's policy carries them.
func managementGrantsAllowed(h *header, member uuid.UUID, s policy.Snapshot) bool {
	return (len(s.Bundle.DNS) == 0 && len(s.Bundle.Registries) == 0) || (h.OriginalMember != uuid.Nil && member == h.OriginalMember)
}

// PublishMemberPolicy passes the exact stored bytes to a member-scoped
// transport. The callback must honor ctx and must not reenter the journal.
func (j *Journal) PublishMemberPolicy(ctx context.Context, member uuid.UUID, expected PolicyPublication, publish func(context.Context, uuid.UUID, PolicyPublication) error) error {
	if _, ok := j.EnrolledMember(member); !ok || publish == nil {
		return ErrUnsafe
	}
	unlock := j.lockMemberPolicy(member)
	defer unlock()
	j.fence.RLock()
	defer j.fence.RUnlock()
	stored, err := j.memberPolicyForPublication(ctx, member, expected)
	if err != nil {
		return err
	}
	stored.Data = slices.Clone(stored.Data)
	return publish(ctx, member, stored)
}

// CheckMemberPolicyCurrent checks publication identity and source atomically.
func (j *Journal) CheckMemberPolicyCurrent(ctx context.Context, member uuid.UUID, expected PolicyPublication) error {
	_, err := j.memberPolicyForPublication(ctx, member, expected)
	return err
}

func (j *Journal) memberPolicyForPublication(ctx context.Context, member uuid.UUID, expected PolicyPublication) (PolicyPublication, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return PolicyPublication{}, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return PolicyPublication{}, err
	}
	return currentMemberPolicy(h, member, expected)
}

func currentMemberPolicy(h *header, member uuid.UUID, expected PolicyPublication) (PolicyPublication, error) {
	stored, ok := h.MemberPolicies[member]
	if !ok || h.Active != expected.Source || stored.Source != expected.Source || stored.Revision != expected.Revision {
		return PolicyPublication{}, ErrStale
	}
	return stored, nil
}

// ActiveMemberPolicies snapshots the outbox for the currently accepted source.
// Publication still checks the exact source and policy again before dispatch.
func (j *Journal) ActiveMemberPolicies(ctx context.Context) (map[uuid.UUID]PolicyPublication, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return nil, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return nil, err
	}
	if j.enrollment == nil {
		return nil, ErrUnsafe
	}
	active := make(map[uuid.UUID]PolicyPublication)
	for member, publication := range h.MemberPolicies {
		if publication.Source == h.Active {
			publication.Data = slices.Clone(publication.Data)
			active[member] = publication
		}
	}
	return active, nil
}

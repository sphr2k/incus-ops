package journal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

var ErrPolicyEpoch = errors.New("broker policy epoch differs from the journal")

// PolicyPublication is the durable outbox for an exact, non-secret bundle.
type PolicyPublication struct {
	Source   Revision
	Revision policy.Revision
	Data     []byte
}

func validPolicyTarget(key manifest.Identity) bool {
	_, err := keyID(key)
	return err == nil && key.Kind == manifest.InstanceKind
}

func validatePolicyHeader(h *header) error {
	seen := make(map[manifest.Identity]bool, len(h.Bound))
	for _, key := range h.Bound {
		if !validPolicyTarget(key) || seen[key] {
			return ErrWrongJournal
		}
		seen[key] = true
	}
	// A migrated journal keeps the standalone broker's refresh claims with
	// the policy its original member inherited; another member's claims
	// belong to that member's own broker policy.
	if publication := h.brokerPolicy(); publication != nil {
		current, err := policy.DecodeBundle(publication.Data)
		source := publication.Source
		if err != nil || current.Revision != publication.Revision || source.Generation == 0 ||
			source.Generation > h.Active.Generation {
			return ErrWrongJournal
		}
		commit := h.Active.Commit
		if source.Generation != h.Active.Generation {
			commit = h.Retired[source.Generation-1]
		}
		if source.Commit != commit {
			return ErrWrongJournal
		}
		for _, grant := range current.Bundle.Bindings {
			if !seen[policyTarget(grant)] {
				return ErrWrongJournal
			}
		}
	}
	owners, err := h.refreshOwners()
	if err != nil {
		return ErrWrongJournal
	}
	for id, claim := range h.RefreshClaims {
		owner, ok := owners[id]
		if !ok || !owner.refresh || !claim.valid() || claim.Revision.Epoch != owner.revision.Epoch ||
			claim.Revision.Generation > owner.revision.Generation ||
			(claim.Revision.Generation == owner.revision.Generation && claim.Revision != owner.revision) {
			return ErrWrongJournal
		}
	}
	return nil
}

// claimOwner is the policy revision that grants a binding, and whether that
// grant refreshes.
type claimOwner struct {
	revision policy.Revision
	refresh  bool
}

// refreshOwners maps every binding ID of every broker's policy to its owner.
func (h *header) refreshOwners() (map[string]claimOwner, error) {
	owners := make(map[string]claimOwner)
	for _, p := range h.policies() {
		snapshot, err := policy.DecodeBundle(p.Data)
		if err != nil {
			return nil, err
		}
		for _, grant := range snapshot.Bundle.Bindings {
			owners[grant.ID] = claimOwner{revision: p.Revision, refresh: grant.RefreshInterval > 0}
		}
	}
	return owners, nil
}

// policies are the policies of every broker: the standalone one or, in a
// cluster journal, one per member.
func (h *header) policies() []PolicyPublication {
	var out []PolicyPublication
	if h.Policy != nil {
		out = append(out, *h.Policy)
	}
	for _, member := range slices.SortedFunc(maps.Keys(h.MemberPolicies), func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) }) {
		out = append(out, h.MemberPolicies[member])
	}
	return out
}

// policyOf is the policy of the broker that serves member, an enrollment ID
// as journal records carry it: the inherited or standalone broker's policy
// for the original member or a record without a member, otherwise that
// member's own broker policy. The result must not be modified.
func (h *header) policyOf(member string) *PolicyPublication {
	if member == "" || (h.OriginalMember != uuid.Nil && member == h.OriginalMember.String()) {
		return h.brokerPolicy()
	}
	id, err := uuid.Parse(member)
	if err != nil {
		return nil
	}
	if p, ok := h.MemberPolicies[id]; ok {
		return &p
	}
	return nil
}

// policyByEpoch is the one broker policy of epoch. Epochs are unique per
// broker, so a refresh claim names its broker by the revision it carries.
func (h *header) policyByEpoch(epoch uuid.UUID) *PolicyPublication {
	for _, p := range h.policies() {
		if p.Revision.Epoch == epoch {
			return &p
		}
	}
	return nil
}

// grantsKey reports whether any broker's policy grants key.
func (h *header) grantsKey(key manifest.Identity) (bool, error) {
	for _, p := range h.policies() {
		snapshot, err := policy.DecodeBundle(p.Data)
		if err != nil {
			return false, ErrWrongJournal
		}
		for _, grant := range snapshot.Bundle.Bindings {
			if policyTarget(grant) == key {
				return true, nil
			}
		}
	}
	return false, nil
}

// recordMember is the member a record's launch belongs to: the member of its
// pending operation, else of its applied state. Empty when standalone.
func recordMember(entry *Entry) string {
	if entry.Pending != nil && entry.Pending.Member != "" {
		return entry.Pending.Member
	}
	if entry.Applied != nil {
		return entry.Applied.Member
	}
	return ""
}

func policyTarget(grant policy.Binding) manifest.Identity {
	return manifest.Identity{Kind: manifest.InstanceKind, Project: grant.Project, Name: grant.Instance}
}

func (j *Journal) BoundInstance(ctx context.Context, key manifest.Identity) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return false, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return false, err
	}
	return slices.Contains(h.Bound, key), nil
}

func (j *Journal) PreparedPolicy(ctx context.Context, epoch uuid.UUID) (PolicyPublication, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return PolicyPublication{}, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return PolicyPublication{}, err
	}
	current := h.brokerPolicy()
	if current == nil {
		return PolicyPublication{}, nil
	}
	if current.Revision.Epoch != epoch {
		return PolicyPublication{}, ErrPolicyEpoch
	}
	result := *current
	result.Data = slices.Clone(result.Data)
	return result, nil
}

// brokerPolicy is the policy of the one broker a runtime reaches with its
// broker client: the standalone policy, or in a migrated cluster journal the
// policy the original member inherited from the standalone broker. Other
// members' policies are never returned. The result must not be modified.
func (h *header) brokerPolicy() *PolicyPublication {
	if h.OriginalMember == uuid.Nil {
		return h.Policy
	}
	if inherited, ok := h.MemberPolicies[h.OriginalMember]; ok {
		return &inherited
	}
	return nil
}

// PreparePolicy records exact bytes before their atomic publication. A changed
// mapping or instance incarnation gets a new binding ID. Unchanged grants
// and identical policy bytes survive retries and restarts.
func (j *Journal) PreparePolicy(ctx context.Context, expected Revision, epoch uuid.UUID,
	grants []policy.Binding,
) (PolicyPublication, error) {
	return j.PreparePolicyWithCredentials(ctx, expected, epoch, grants, nil, nil)
}

func (j *Journal) PreparePolicyWithCredentials(ctx context.Context, expected Revision, epoch uuid.UUID,
	grants []policy.Binding, registries []policy.RegistryGrant, dns map[string]policy.DNSGrant,
) (PolicyPublication, error) {
	return j.preparePolicy(ctx, expected, uuid.Nil, epoch, grants, registries, dns)
}

// PrepareMemberPolicy records the complete policy of the broker on member, an
// enrolled member other than the original one, before its publication. It
// shares the original broker's preparer: binding IDs come from the same
// allocator and stay unique across members, an unchanged grant keeps its ID,
// and identical bytes keep their generation. It keeps only grants of
// workloads applied on member and placed there by the accepted snapshot. DNS
// and registry grants never reach another member's broker.
func (j *Journal) PrepareMemberPolicy(ctx context.Context, expected Revision, member, epoch uuid.UUID, grants []policy.Binding) (PolicyPublication, error) {
	if _, ok := j.EnrolledMember(member); !ok {
		return PolicyPublication{}, ErrUnsafe
	}
	unlock := j.lockMemberPolicy(member)
	defer unlock()
	return j.preparePolicy(ctx, expected, member, epoch, grants, nil, nil)
}

// preparePolicy prepares the original or standalone broker's policy when
// member is nil, otherwise the policy of member's own broker.
func (j *Journal) preparePolicy(ctx context.Context, expected Revision, member, epoch uuid.UUID,
	grants []policy.Binding, registries []policy.RegistryGrant, dns map[string]policy.DNSGrant,
) (PolicyPublication, error) {
	if epoch == uuid.Nil || expected.Generation == 0 {
		return PolicyPublication{}, ErrUnsafe
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	var result PolicyPublication
	err := j.modify(ctx, newDocument(headerID, document{}), func(doc *document) error {
		h := doc.Header
		if h == nil {
			return ErrWrongJournal
		}
		// A cluster journal keeps broker policy per member. The original
		// member, whose broker the runtime's one broker client reaches,
		// continues its inherited policy; starting a single policy would
		// restart the generation of that epoch.
		original := h.OriginalMember
		if member == uuid.Nil && j.enrollment != nil && original == uuid.Nil {
			return ErrUnsafe
		}
		if member != uuid.Nil && (j.enrollment == nil || member == original) {
			return ErrUnsafe
		}
		if h.Active != expected {
			return ErrStale
		}
		// target keys the prepared policy in the outbox; its grants are
		// limited to workloads applied on that member.
		target := original
		current := h.brokerPolicy()
		var placed map[manifest.Identity]bool
		if member != uuid.Nil {
			target, current = member, nil
			if p, ok := h.MemberPolicies[member]; ok {
				current = &p
			}
			if len(grants) != 0 {
				var err error
				if placed, err = j.placedOn(h, member); err != nil {
					return err
				}
			}
		}
		var before policy.Snapshot
		if current != nil {
			if current.Revision.Epoch != epoch {
				return ErrPolicyEpoch
			}
			var err error
			before, err = policy.DecodeBundle(current.Data)
			if err != nil || before.Revision != current.Revision {
				return ErrWrongJournal
			}
		}
		prior := make(map[manifest.Identity]policy.Binding, len(before.Bundle.Bindings))
		for _, existing := range before.Bundle.Bindings {
			prior[policyTarget(existing)] = existing
		}
		next := policy.Bundle{Version: policy.Version, Epoch: epoch, Generation: before.Revision.Generation,
			Bindings: make([]policy.Binding, 0, len(grants)), Registries: registries, DNS: dns}
		for _, grant := range grants {
			key := policyTarget(grant)
			if grant.ID != "" || !slices.Contains(h.Bound, key) {
				return ErrUnsafe
			}
			id, err := j.entryKeyID(key)
			if err != nil {
				return ErrUnsafe
			}
			record, err := j.state.Get(ctx, entryPointer(id))
			if state.IsNotFoundError(err) {
				continue
			}
			if err != nil {
				return ErrUnavailable
			}
			entry := record.(*entryResource).TypedSpec().Entry
			if entry == nil || entry.Key != key || entry.Applied == nil ||
				entry.Applied.Marker.Resource != grant.ResourceID || entry.Applied.Retained {
				// Native authority changed since the caller observed it.
				// Drop this grant without delaying independent revocations.
				continue
			}
			if target != uuid.Nil && entry.Applied.Member != target.String() {
				// Another member's workload is not this broker's.
				continue
			}
			if placed != nil && !placed[key] {
				// Ownership records outlive their declarations; only the
				// accepted snapshot places a workload on this member.
				continue
			}
			existing := prior[key]
			unchanged := existing.ResourceID == grant.ResourceID && existing.Provider == grant.Provider &&
				maps.Equal(existing.Env, grant.Env) && maps.Equal(existing.Files, grant.Files) &&
				maps.EqualFunc(existing.Outputs, grant.Outputs, func(a, b policy.Projection) bool {
					return a.Selector() == b.Selector()
				})
			if pending := entry.Pending; pending != nil && (!unchanged || !pending.RetainsResource(grant.ResourceID) ||
				pending.Action == Rebuild && !existing.SameGrant(grant)) {
				continue
			}
			if unchanged {
				grant.ID = existing.ID
			} else {
				var id [16]byte
				if _, err := rand.Read(id[:]); err != nil {
					return ErrUnavailable
				}
				grant.ID = "b-" + hex.EncodeToString(id[:])
			}
			next.Bindings = append(next.Bindings, grant)
		}
		store := func(publication PolicyPublication) error {
			if target == uuid.Nil {
				h.Policy = &publication
				return nil
			}
			if h.MemberPolicies == nil {
				h.MemberPolicies = make(map[uuid.UUID]PolicyPublication)
			}
			h.MemberPolicies[target] = publication
			return j.validateMemberPolicies(h)
		}
		if current != nil {
			_, revision, err := next.Encode()
			if err != nil {
				return err
			}
			if current.Revision == revision {
				result = *current
				result.Source = expected
				return store(result)
			}
		}
		if next.Generation == ^uint64(0) {
			return ErrRegression
		}
		next.Generation++
		data, revision, err := next.Encode()
		if err != nil {
			return err
		}
		result = PolicyPublication{Source: expected, Revision: revision, Data: data}
		if err := store(result); err != nil {
			return err
		}
		// Drop the claims of grants no broker's policy refreshes any more;
		// another broker's claims stay.
		owners, err := h.refreshOwners()
		if err != nil {
			return ErrWrongJournal
		}
		for id := range h.RefreshClaims {
			if !owners[id].refresh {
				delete(h.RefreshClaims, id)
			}
		}
		return nil
	})
	result.Data = slices.Clone(result.Data)
	return result, err
}

// PublishPreparedPolicy keeps the accepted source fixed through the durable
// file replacement. A newer Git snapshot wins before any stale write begins.
func (j *Journal) PublishPreparedPolicy(ctx context.Context, expected PolicyPublication,
	publish func(PolicyPublication) error,
) error {
	if publish == nil {
		return ErrUnsafe
	}
	j.fence.RLock()
	defer j.fence.RUnlock()
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	current := h.brokerPolicy()
	if h.Active != expected.Source || current == nil || current.Revision != expected.Revision {
		return ErrStale
	}
	prepared := *current
	prepared.Data = slices.Clone(prepared.Data)
	return publish(prepared)
}

// SubmitDNSPolicy fences one DNS write against activation of a newer Git revision.
func (j *Journal) SubmitDNSPolicy(ctx context.Context, expected PolicyPublication, submit func() error) error {
	j.fence.RLock()
	defer j.fence.RUnlock()
	current, err := j.PreparedPolicy(ctx, expected.Revision.Epoch)
	if err != nil {
		return err
	}
	if current.Source != expected.Source || current.Revision != expected.Revision {
		return ErrStale
	}
	active, err := j.Active(ctx)
	if err != nil {
		return err
	}
	if active != expected.Source {
		return ErrStale
	}
	return submit()
}

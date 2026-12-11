package journal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"slices"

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
	// the policy its original member inherited.
	publication := h.Policy
	if inherited, ok := h.MemberPolicies[h.OriginalMember]; publication == nil && h.OriginalMember != uuid.Nil && ok {
		publication = &inherited
	}
	if publication == nil {
		if len(h.RefreshClaims) != 0 {
			return ErrWrongJournal
		}
		return nil
	}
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
	active := make(map[string]bool, len(current.Bundle.Bindings))
	for _, grant := range current.Bundle.Bindings {
		active[grant.ID] = grant.RefreshInterval > 0
		if !seen[policyTarget(grant)] {
			return ErrWrongJournal
		}
	}
	for id, claim := range h.RefreshClaims {
		if !active[id] || !claim.valid() || claim.Revision.Epoch != publication.Revision.Epoch || claim.Revision.Generation > publication.Revision.Generation || (claim.Revision.Generation == publication.Revision.Generation && claim.Revision != publication.Revision) {
			return ErrWrongJournal
		}
	}
	return nil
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
	if err != nil || h.Policy == nil {
		return PolicyPublication{}, err
	}
	if h.Policy.Revision.Epoch != epoch {
		return PolicyPublication{}, ErrPolicyEpoch
	}
	result := *h.Policy
	result.Data = slices.Clone(result.Data)
	return result, nil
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
	// A cluster journal keeps broker policy per member. Starting a single
	// policy here would restart the generation of an inherited epoch.
	if epoch == uuid.Nil || expected.Generation == 0 || j.enrollment != nil {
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
		if h.Active != expected {
			return ErrStale
		}
		var before policy.Snapshot
		if h.Policy != nil {
			if h.Policy.Revision.Epoch != epoch {
				return ErrPolicyEpoch
			}
			var err error
			before, err = policy.DecodeBundle(h.Policy.Data)
			if err != nil || before.Revision != h.Policy.Revision {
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
			existing := prior[key]
			unchanged := existing.ResourceID == grant.ResourceID && existing.Provider == grant.Provider &&
				maps.Equal(existing.Env, grant.Env) && maps.Equal(existing.Files, grant.Files) &&
				maps.EqualFunc(existing.Outputs, grant.Outputs, func(a, b policy.Projection) bool {
					return a.Selector() == b.Selector()
				})
			if pending := entry.Pending; pending != nil && (!unchanged || pending.Marker.Resource != grant.ResourceID ||
				(pending.Action != Update && pending.Action != Power)) {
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
		if h.Policy != nil {
			_, revision, err := next.Encode()
			if err != nil {
				return err
			}
			if h.Policy.Revision == revision {
				h.Policy.Source = expected
				result = *h.Policy
				return nil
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
		h.Policy = &result
		active := make(map[string]bool, len(next.Bindings))
		for _, grant := range next.Bindings {
			active[grant.ID] = grant.RefreshInterval > 0
		}
		for id := range h.RefreshClaims {
			if !active[id] {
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
	if h.Active != expected.Source || h.Policy == nil || h.Policy.Revision != expected.Revision {
		return ErrStale
	}
	prepared := *h.Policy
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

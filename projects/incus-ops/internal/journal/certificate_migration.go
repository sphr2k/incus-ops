package journal

import (
	"context"
	"time"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// InheritedCertificateRuns is captured once before the receipt-aware runtime
// starts reconciling. It identifies existing starts whose application was not
// observed. It does not record an application receipt.
type InheritedCertificateRuns struct {
	Version uint8 `json:",omitempty"`
	Runs    map[string]CertificateRunEvidence
}

// Captured distinguishes a completed snapshot from an empty marker written by
// the preview runtime before the handoff snapshot could be read.
func (r *InheritedCertificateRuns) Captured() bool {
	return r != nil && (r.Version != 0 || len(r.Runs) != 0)
}

// RecordCertificateApplication retains the opaque application evidence for
// the current launch. This never updates operation history or broker ACKs.
func (j *Journal) RecordCertificateApplication(ctx context.Context, key manifest.Identity, source Revision,
	publication policy.Revision, application CertificateRunEvidence,
) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	entry, err := j.readEntry(ctx, key)
	if err != nil {
		return err
	}
	prepared := h.policyOf(recordMember(&entry))
	if h.Active != source || prepared == nil || prepared.Source != source || prepared.Revision != publication {
		return ErrStale
	}
	if entry.Pending != nil || entry.Applied == nil || entry.Applied.Retained || entry.Launch == nil ||
		*entry.Launch != application.Launch || entry.Applied.NativeUUID == "" ||
		entry.Applied.NativeUUID != application.NativeUUID || application.StartedAt.IsZero() {
		return ErrOwnership
	}
	if prior := entry.CertificateApplication; prior != nil && prior.Launch == application.Launch &&
		prior.NativeUUID == application.NativeUUID && prior.StartedAt.Equal(application.StartedAt) &&
		prior.Generations.Equal(application.Generations) {
		return nil
	}
	return j.editEntry(ctx, key, func(entry *Entry) error {
		application.Generations = application.Generations.Clone()
		entry.CertificateApplication = &application
		return nil
	})
}

type CertificateRunEvidence struct {
	Launch      Launch
	NativeUUID  string
	StartedAt   time.Time
	Generations policy.CertificateGenerations
}

func (r *InheritedCertificateRuns) clone() *InheritedCertificateRuns {
	if r == nil {
		return nil
	}
	copy := &InheritedCertificateRuns{Version: r.Version, Runs: make(map[string]CertificateRunEvidence, len(r.Runs))}
	for binding, run := range r.Runs {
		run.Generations = run.Generations.Clone()
		copy.Runs[binding] = run
	}
	return copy
}

func (j *Journal) RecordInheritedCertificateRuns(ctx context.Context, expected Revision, runs InheritedCertificateRuns) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	return j.modify(ctx, newDocument(headerID, document{}), func(doc *document) error {
		h := doc.Header
		if h == nil || h.Active != expected {
			return ErrStale
		}
		if !h.InheritedCertificates.Captured() {
			runs.Version = 1
			h.InheritedCertificates = runs.clone()
		}
		return nil
	})
}

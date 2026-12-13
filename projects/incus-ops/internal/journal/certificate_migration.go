package journal

import (
	"context"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// InheritedCertificateRuns is captured once before the receipt-aware runtime
// starts reconciling. It identifies existing starts whose application was not
// observed. It does not record an application receipt.
type InheritedCertificateRuns struct {
	Runs map[string]InheritedCertificateRun
}

type InheritedCertificateRun struct {
	Launch      Launch
	NativeUUID  string
	StartedAt   time.Time
	Generations policy.CertificateGenerations
}

func (r *InheritedCertificateRuns) clone() *InheritedCertificateRuns {
	if r == nil {
		return nil
	}
	copy := &InheritedCertificateRuns{Runs: make(map[string]InheritedCertificateRun, len(r.Runs))}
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
		if h.InheritedCertificates == nil {
			h.InheritedCertificates = runs.clone()
		}
		return nil
	})
}

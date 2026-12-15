package journal

import (
	"context"
	"encoding/json"
	"slices"
)

type Readback struct {
	Revision              Revision
	Snapshot              json.RawMessage
	Entries               []Entry
	InheritedCertificates *InheritedCertificateRuns
}

// Readback samples the active snapshot and applied records under one lock.
// The publisher selects its sanitized fields from this private result.
func (j *Journal) Readback(ctx context.Context) (Readback, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return Readback{}, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return Readback{}, err
	}
	entries, err := j.readEntries(ctx)
	if err != nil {
		return Readback{}, err
	}
	result := Readback{Revision: h.Active, Snapshot: slices.Clone(h.Snapshot), Entries: entries,
		InheritedCertificates: h.InheritedCertificates.clone()}
	return result, nil
}

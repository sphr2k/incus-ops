package journal

import (
	"context"
	"slices"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// ForgetAbsent clears ownership of an unbound identity after the caller
// verifies native absence. The marker fences the incarnation being forgotten.
func (j *Journal) ForgetAbsent(ctx context.Context, key manifest.Identity, rev Revision, marker Marker) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	if err := j.checkActive(ctx, rev); err != nil {
		return err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	granted, err := h.grantsKey(key)
	if err != nil {
		return err
	}
	if slices.Contains(h.Bound, key) || granted {
		return ErrOwnership
	}
	entry, err := j.readEntry(ctx, key)
	if err != nil {
		return err
	}
	if entry.Applied == nil || entry.Applied.Marker != marker || entry.Launch != nil {
		return ErrOwnership
	}
	return j.destroyEntry(ctx, key)
}

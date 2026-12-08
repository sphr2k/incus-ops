package journal

import (
	"context"
	"errors"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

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
	return manifest.CheckInstancePlacementTransition(previous, next)
}

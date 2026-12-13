package journal

import (
	"context"
	"time"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// SecretRecovery identifies the running incarnation for which a recovery
// restart was admitted. It remains in force across broker sessions and native
// starts until a current run has corroborating startup evidence.
type SecretRecovery struct {
	BindingID  string
	NativeUUID string
	StartedAt  time.Time
}

func (r *SecretRecovery) Covers(run SecretRecovery) bool {
	return r != nil && r.BindingID == run.BindingID && r.NativeUUID == run.NativeUUID
}

// ReconcileSecretRecovery changes only the single recovery allowance for this
// binding. A confirmed, older observation cannot restore that allowance.
func (j *Journal) ReconcileSecretRecovery(ctx context.Context, key manifest.Identity, source Revision,
	publication policy.Revision, run SecretRecovery, confirmed bool,
) (bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return false, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return false, err
	}
	if err := checkRefreshBinding(h, source, publication, run.BindingID); err != nil {
		return false, err
	}
	admitted := false
	err = j.editEntry(ctx, key, func(entry *Entry) error {
		if entry.Pending != nil || entry.Launch == nil || entry.Launch.BindingID != run.BindingID ||
			entry.Applied == nil || entry.Applied.Retained || run.NativeUUID == "" ||
			entry.Applied.NativeUUID != run.NativeUUID || run.StartedAt.IsZero() {
			return ErrOwnership
		}
		prior := entry.SecretRecovery
		if confirmed {
			if prior.Covers(run) && !run.StartedAt.Before(prior.StartedAt) {
				entry.SecretRecovery = nil
			}
			return nil
		}
		if !prior.Covers(run) {
			entry.SecretRecovery = &run
			admitted = true
		}
		return nil
	})
	return admitted && err == nil, err
}

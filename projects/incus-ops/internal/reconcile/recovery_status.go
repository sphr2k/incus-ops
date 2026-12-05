package reconcile

import (
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/journal"
)

// RecoveryStatus describes a durable pending intent and the last verification
// step it could not pass. It carries no native payloads or error strings.
type RecoveryStatus struct {
	Action    journal.Action
	Phase     journal.Phase
	Intent    uuid.UUID
	Revision  string
	Operation uuid.UUID `json:",omitzero"`
	Reason    string
}

// RecoveryError carries safe status details alongside the original error category.
type RecoveryError struct {
	status RecoveryStatus
	cause  error
}

func (e *RecoveryError) Error() string          { return ErrRecovery.Error() }
func (e *RecoveryError) Unwrap() error          { return e.cause }
func (e *RecoveryError) Status() RecoveryStatus { return e.status }

func pendingRecovery(intent *journal.Intent, reason string, cause error) error {
	return &RecoveryError{
		status: RecoveryStatus{
			Action: intent.Action, Phase: intent.Phase, Intent: intent.ID,
			Revision: intent.Revision.Commit, Operation: intent.Operation, Reason: reason,
		},
		cause: cause,
	}
}

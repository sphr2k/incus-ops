package policy

import (
	"time"

	"github.com/google/uuid"
)

const (
	StartupHeader     = "X-Incus-Ops-Startup"
	ConfirmPath       = "/v1/startup/confirm"
	StartupFailedPath = "/v1/startup/failed"
	StartupWindow     = 2 * time.Minute
)

type StartupIntent struct {
	Session  uuid.UUID `json:"session"`
	ID       uuid.UUID `json:"id"`
	IssuedAt time.Time `json:"issuedAt"`
	Consumed uuid.UUID `json:"consumed,omitempty"`
}

func (intent StartupIntent) Active(session uuid.UUID, now time.Time) bool {
	return intent.Session == session && !intent.IssuedAt.After(now) && now.Sub(intent.IssuedAt) < StartupWindow
}

type RefreshResult struct {
	// Startup identifies the refresh claim domain. A Live recovery has a
	// broker-issued claim identity and a zero StartupConfirmedAt.
	Startup uuid.UUID `json:"startup"`
	Event   uuid.UUID `json:"event,omitempty"`
	State   string    `json:"state"`
	// Restart and Live name the activation scopes whose outputs differ from
	// the confirmed baseline. They are set only for RefreshChanged.
	Restart bool `json:"restartChanged,omitempty"`
	Live    bool `json:"liveChanged,omitempty"`
	// Generations counts, per scope, what is published and what the workload
	// confirmed as applied.
	Generations RefreshGenerations `json:"generations,omitzero"`
	// AppliedCertificates identifies the certificate material in the confirmed outputs.
	AppliedCertificates CertificateGenerations `json:"appliedCertificates,omitzero"`
	CheckedAt           time.Time              `json:"checkedAt,omitempty"`
	StartupConfirmedAt  time.Time              `json:"startupConfirmedAt,omitzero"`
}

// RefreshGenerations are per-scope counters of one broker session. A scope's
// published generation advances whenever its outputs change; its applied
// generation is the one the workload confirmed by a startup or a confirmed
// Live update. They are plain counters and carry nothing of the content.
type RefreshGenerations struct {
	RestartApplied   uint64 `json:"restartApplied,omitempty"`
	RestartPublished uint64 `json:"restartPublished,omitempty"`
	LiveApplied      uint64 `json:"liveApplied,omitempty"`
	LivePublished    uint64 `json:"livePublished,omitempty"`
}

// LiveRecovery identifies Live evidence from materialization without a
// startup receipt. A settled recovery's CheckedAt is its delivery time.
func (result RefreshResult) LiveRecovery() bool {
	return result.Startup != uuid.Nil && result.StartupConfirmedAt.IsZero() && !result.Restart &&
		result.Generations.RestartPublished == 0 && result.Generations.LivePublished > 0 &&
		(result.Live || result.Generations.LiveApplied > 0)
}

func (result RefreshResult) Fresh(now time.Time) bool {
	return !result.CheckedAt.IsZero() && !result.CheckedAt.After(now) && now.Sub(result.CheckedAt) < StartupWindow
}

const (
	RefreshUnconfirmed = "secret_refresh_waiting_for_startup"
	RefreshUnavailable = "secret_refresh_provider_unavailable"
	RefreshUnchanged   = "secret_refresh_unchanged"
	RefreshChanged     = "secret_refresh_changed"
)

type RefreshReport struct {
	Revision
	Session     uuid.UUID                `json:"session"`
	RefreshedAt time.Time                `json:"refreshedAt"`
	Results     map[string]RefreshResult `json:"results,omitempty"`
}

func (report RefreshReport) Current(expected Revision, now time.Time, maxAge time.Duration) bool {
	return report.Revision == expected && report.Session != uuid.Nil &&
		!report.RefreshedAt.After(now) && now.Sub(report.RefreshedAt) < maxAge
}

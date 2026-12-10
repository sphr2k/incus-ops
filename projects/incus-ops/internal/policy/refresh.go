package policy

import (
	"time"

	"github.com/google/uuid"
)

const (
	StartupHeader = "X-Incus-Ops-Startup"
	ConfirmPath   = "/v1/startup/confirm"
	StartupWindow = 2 * time.Minute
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
	Startup uuid.UUID `json:"startup"`
	Event   uuid.UUID `json:"event,omitempty"`
	State   string    `json:"state"`
	// Restart and Live name the activation scopes whose outputs differ from
	// the confirmed baseline. They are set only for RefreshChanged.
	Restart   bool      `json:"restartChanged,omitempty"`
	Live      bool      `json:"liveChanged,omitempty"`
	// LiveApplied identifies the last Live change confirmed as applied since
	// Startup. It is an opaque event identifier, not derived from content.
	LiveApplied uuid.UUID `json:"liveApplied,omitempty"`
	CheckedAt time.Time `json:"checkedAt,omitempty"`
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

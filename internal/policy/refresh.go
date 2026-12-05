package policy

import (
	"os"
	"time"

	"github.com/google/uuid"
)

const (
	RefreshFile   = "refresh.json"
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

// StartupFile is only called with a validated broker binding ID.
func StartupFile(binding string) string { return "startup-" + binding + ".json" }

func ReadStartup(root *os.Root, binding string) (StartupIntent, error) {
	var intent StartupIntent
	if !ValidBindingID(binding) {
		return intent, ErrMalformed
	}
	raw, err := ReadFile(root, StartupFile(binding), 1024)
	if err != nil {
		return intent, err
	}
	if DecodeStrict(raw, &intent) != nil || intent.Session == uuid.Nil || intent.ID == uuid.Nil || intent.IssuedAt.IsZero() {
		return StartupIntent{}, ErrMalformed
	}
	return intent, nil
}

func (intent StartupIntent) Active(session uuid.UUID, now time.Time) bool {
	return intent.Session == session && !intent.IssuedAt.After(now) && now.Sub(intent.IssuedAt) < StartupWindow
}

type RefreshResult struct {
	Startup   uuid.UUID `json:"startup"`
	Event     uuid.UUID `json:"event,omitempty"`
	State     string    `json:"state"`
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

func ReadRefreshReport(root *os.Root) (RefreshReport, error) {
	var report RefreshReport
	raw, err := ReadFile(root, RefreshFile, MaxBundleSize)
	if err != nil {
		return report, err
	}
	if DecodeStrict(raw, &report) != nil || !report.Revision.Valid() || report.Session == uuid.Nil || report.RefreshedAt.IsZero() {
		return RefreshReport{}, ErrMalformed
	}
	for id, result := range report.Results {
		switch result.State {
		case RefreshUnconfirmed:
			if result.Startup != uuid.Nil || result.Event != uuid.Nil {
				return RefreshReport{}, ErrMalformed
			}
		case RefreshUnavailable, RefreshUnchanged:
			if result.Startup == uuid.Nil || result.Event != uuid.Nil {
				return RefreshReport{}, ErrMalformed
			}
		case RefreshChanged:
			if result.Startup == uuid.Nil || result.Event == uuid.Nil {
				return RefreshReport{}, ErrMalformed
			}
		default:
			return RefreshReport{}, ErrMalformed
		}
		if !ValidBindingID(id) {
			return RefreshReport{}, ErrMalformed
		}
	}
	return report, nil
}

func (report RefreshReport) Current(expected Revision, now time.Time, maxAge time.Duration) bool {
	return report.Revision == expected && report.Session != uuid.Nil &&
		!report.RefreshedAt.After(now) && now.Sub(report.RefreshedAt) < maxAge
}

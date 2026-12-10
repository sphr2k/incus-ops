package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// Accepting a Certificate declaration is not issuance. Readback reports the
// certificate as converged only for a current, successful issuance observed
// for the active revision.
func TestCertificateReadbackFollowsIssuanceNotAcceptance(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	active := journal.Revision{Commit: strings.Repeat("a", 40), Generation: 2}
	other := journal.Revision{Commit: strings.Repeat("b", 40), Generation: 1}
	expiry := now.Add(60 * 24 * time.Hour)
	for _, test := range []struct {
		name          string
		status        *CertificateStatus
		state, reason string
		notAfter      time.Time
	}{
		{"never observed", nil, deploymentstatus.Pending, "certificate_unobserved", time.Time{}},
		{"issued for the active revision", &CertificateStatus{Revision: active, Ready: true, Reason: "certificate_ready", NotAfter: expiry, ObservedAt: now.Add(-time.Minute)},
			deploymentstatus.Verified, "certificate_ready", expiry},
		{"issuance failed", &CertificateStatus{Revision: active, Reason: "certificate_issuance_failed", ObservedAt: now.Add(-time.Minute)},
			deploymentstatus.Unhealthy, "certificate_issuance_failed", time.Time{}},
		{"waiting for policy", &CertificateStatus{Revision: active, Reason: "policy_waiting_for_ack", ObservedAt: now.Add(-time.Minute)},
			deploymentstatus.Pending, "policy_waiting_for_ack", time.Time{}},
		{"observed for another revision", &CertificateStatus{Revision: other, Ready: true, Reason: "certificate_ready", NotAfter: expiry, ObservedAt: now.Add(-time.Minute)},
			deploymentstatus.Pending, "certificate_status_stale", time.Time{}},
		{"observation too old", &CertificateStatus{Revision: active, Ready: true, Reason: "certificate_ready", NotAfter: expiry, ObservedAt: now.Add(-3 * certSyncInterval)},
			deploymentstatus.Pending, "certificate_status_stale", time.Time{}},
		{"issued but already expired", &CertificateStatus{Revision: active, Ready: true, Reason: "certificate_ready", NotAfter: now.Add(-time.Hour), ObservedAt: now.Add(-time.Minute)},
			deploymentstatus.Unhealthy, "certificate_expired", now.Add(-time.Hour)},
		{"revocation of a removed certificate failed", &CertificateStatus{Revision: active, Reason: certRevocationFailed, ObservedAt: now.Add(-time.Minute)},
			deploymentstatus.Unhealthy, certRevocationFailed, time.Time{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			st := state.WrapCore(inmem.NewState())
			if test.status != nil {
				if err := st.Create(t.Context(), typed.NewResource[CertificateStatus, certStatusExtension](metadata(certStatusType, "edge"), *test.status)); err != nil {
					t.Fatal(err)
				}
			}
			publisher := &statusPublisher{runtime: &Runtime{st: st}}
			item := configurationStatus(manifest.CertificateKind, manifest.Metadata{Name: "edge", Project: "example"})
			publisher.certificate(t.Context(), &item, active, now)
			if item.Reconciliation.State != test.state || item.Reconciliation.Reason != test.reason {
				t.Fatalf("reconciliation = %+v, want %s/%s", item.Reconciliation, test.state, test.reason)
			}
			var got time.Time
			if item.Certificate != nil {
				got = item.Certificate.NotAfter
			}
			if !got.Equal(test.notAfter) {
				t.Fatalf("notAfter = %v, want %v", got, test.notAfter)
			}
			if test.state == deploymentstatus.Verified && item.AppliedRevision != active.Commit {
				t.Fatalf("issued certificate lacks the applied revision: %q", item.AppliedRevision)
			}
		})
	}
}

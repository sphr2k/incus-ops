package deploymentstatus

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestStrictRolloutEvidence(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	revision, digest := strings.Repeat("a", 40), "sha256:"+strings.Repeat("b", 64)
	child := "sha256:" + strings.Repeat("c", 64)
	healthy := func() Deployment {
		verified := Condition{State: Verified, Reason: "test_verified"}
		fingerprint := strings.Repeat("d", 64)
		role := func(kind, name string) Role {
			return Role{Role: kind, Name: name, State: "Running", Architecture: "x86_64", Fingerprint: fingerprint,
				PlatformDigest: child, ObservedAt: now, StartedAt: now.Add(-time.Hour)}
		}
		resource := func(name string) Resource {
			return Resource{Kind: "Instance", Name: name, Project: "example", Accepted: true,
				Reconciliation: verified, Health: Condition{State: NotApplicable, Reason: "service_not_declared"}}
		}
		return Deployment{
			SchemaVersion: SchemaVersion, ServerID: uuid.New(), ControllerID: uuid.New(), Project: "example",
			PublishedAt: now, ActiveRevision: revision, AppliedRevision: revision,
			Source:      Source{Condition: verified, CandidateRevision: revision, VerifiedAt: now, ValidUntil: now.Add(time.Minute)},
			Observation: verified, Journal: verified, Handoff: verified,
			Release: Release{Condition: verified, ManagementIdentity: strings.Repeat("e", 64), PinnedDigest: digest,
				Version: "v0.1.0", SourceRevision: strings.Repeat("f", 40),
				Roles: []Role{role("reconciler", "reconcile"), role("broker", "broker")}},
			Broker: Broker{Condition: verified, PolicyEpoch: uuid.New(), PolicyGeneration: 1, PolicyHash: fingerprint,
				Session: uuid.New(), ObservedAt: now},
			Resources: []Resource{resource("reconcile"), resource("broker")},
		}
	}
	if result := healthy().Evaluate(now, revision, child); result.State != Verified {
		t.Fatalf("valid platform digest: %+v", result)
	}
	certificate := func(delivered, applied string, observed, expires time.Time) Resource {
		return Resource{Kind: "Certificate", Name: "edge", Project: "example", Accepted: true,
			Reconciliation: Condition{State: Verified, Reason: "certificate_ready"}, Health: Condition{State: NotApplicable, Reason: "service_not_declared"},
			Certificate: &CertificateLifecycle{Issuance: Condition{State: Verified, Reason: "certificate_ready"},
				IssuedGeneration: "cert-current", NotAfter: now.Add(time.Hour), ObservedAt: now, Consumers: []CertificateConsumer{
					{Condition: Condition{State: Verified, Reason: "certificate_application_observed"}, Project: "example", Instance: "edge",
						Scope: "Live", DeliveredGeneration: delivered, AppliedGeneration: applied, ObservedAt: observed, FreshUntil: expires},
				}},
		}
	}
	for _, test := range []struct {
		name, reason string
		change       func(*Deployment)
	}{
		{"healthy", "rollout_converged", func(d *Deployment) {}},
		{"proven absent orphan", "rollout_converged", func(d *Deployment) {
			d.Resources = append(d.Resources, Resource{Kind: "Instance", Project: "example", Name: "old",
				Observed: Observed{State: "Missing"}, Reconciliation: Condition{State: Verified, Reason: AbsentOrphanReason}})
		}},
		{"proven absent volume", "rollout_converged", func(d *Deployment) {
			d.Resources = append(d.Resources, Resource{Kind: "StorageVolume", Project: "example", Pool: "local", Name: "old",
				Observed: Observed{State: "Missing"}, Reconciliation: Condition{State: Verified, Reason: AbsentVolumeReason}})
		}},
		{"volume with instance orphan reason", "resource_not_converged", func(d *Deployment) {
			d.Resources = append(d.Resources, Resource{Kind: "StorageVolume", Project: "example", Pool: "local", Name: "old",
				Observed: Observed{State: "Missing"}, Reconciliation: Condition{State: Verified, Reason: AbsentOrphanReason}})
		}},
		{"unverified orphan", "resource_not_converged", func(d *Deployment) {
			d.Resources = append(d.Resources, Resource{Kind: "Instance", Project: "example", Name: "old",
				Observed: Observed{State: "Missing"}, Reconciliation: Condition{State: Pending, Reason: AbsentOrphanReason}})
		}},
		{"present orphan", "resource_not_converged", func(d *Deployment) {
			d.Resources = append(d.Resources, Resource{Kind: "Instance", Project: "example", Name: "old",
				Observed: Observed{State: "Present"}, Reconciliation: Condition{State: Verified, Reason: AbsentOrphanReason}})
		}},
		{"old file", "status_stale", func(d *Deployment) { d.PublishedAt = now.Add(-MaxAge - time.Second) }},
		{"wrong revision", "revision_mismatch", func(d *Deployment) { d.ActiveRevision = strings.Repeat("1", 40) }},
		{"rejected source", "source_unverified", func(d *Deployment) { d.Source.CandidateRevision = strings.Repeat("1", 40) }},
		{"blocked candidate", BlockedReason, func(d *Deployment) {
			d.Source.Condition = Condition{State: Unknown, Reason: BlockedReason}
			d.Source.CandidateRevision = strings.Repeat("1", 40)
		}},
		{"incomplete inventory", "observation_incomplete", func(d *Deployment) { d.Observation.State = Unknown }},
		{"journal read failure", "journal_unavailable", func(d *Deployment) { d.Journal.State = Unknown }},
		{"unfinished handoff", "handoff_unverified", func(d *Deployment) { d.Handoff.State = Pending }},
		{"stopped role", "role_not_running", func(d *Deployment) { d.Release.Roles[1].State = "Stopped" }},
		{"missing image mapping", "roles_unverified", func(d *Deployment) { d.Release.Roles[1].PlatformDigest = "" }},
		{"different native image", "roles_unverified", func(d *Deployment) { d.Release.Roles[1].Fingerprint = strings.Repeat("2", 64) }},
		{"wrong digest", "release_digest_mismatch", func(d *Deployment) { d.Release.PinnedDigest = "sha256:" + strings.Repeat("2", 64) }},
		{"missing broker ACK", "broker_ack_unverified", func(d *Deployment) { d.Broker.State = Unknown }},
		{"stale broker ACK", "broker_ack_unverified", func(d *Deployment) { d.Broker.ObservedAt = now.Add(-MaxAckAge - time.Second) }},
		{"reported material delivered", "rollout_converged", func(d *Deployment) {
			d.Broker.Material = Condition{State: Verified, Reason: "material_delivered"}
		}},
		{"acknowledged without available material", "material_unavailable", func(d *Deployment) {
			d.Broker.Material = Condition{State: Pending, Reason: "material_unavailable"}
		}},
		{"acknowledged with material denied", "material_denied", func(d *Deployment) {
			d.Broker.Material = Condition{State: Unhealthy, Reason: "material_denied"}
		}},
		{"acknowledged with unknown material state", "material_unreported", func(d *Deployment) {
			d.Broker.Material = Condition{State: Unknown, Reason: "material_unreported"}
		}},
		{"applied certificate", "rollout_converged", func(d *Deployment) {
			d.Resources = append(d.Resources, certificate("cert-current", "cert-current", now, now.Add(time.Minute)))
		}},
		{"certificate delivered but not applied", "certificate_application_unverified", func(d *Deployment) {
			d.Resources = append(d.Resources, certificate("cert-current", "cert-old", now, now.Add(time.Minute)))
		}},
		{"intentionally stopped certificate consumer", "rollout_converged", func(d *Deployment) {
			resource := certificate("", "", time.Time{}, time.Time{})
			resource.Certificate.Consumers[0].Condition = Condition{State: NotApplicable, Reason: CertificateConsumerStopped}
			d.Resources = append(d.Resources, resource)
		}},
		{"unmanaged certificate consumer", "rollout_converged", func(d *Deployment) {
			resource := certificate("", "", time.Time{}, time.Time{})
			resource.Certificate.Consumers[0].Condition = Condition{State: NotApplicable, Reason: CertificateConsumerUnmanaged}
			d.Resources = append(d.Resources, resource)
		}},
		{"inherited certificate with current delivery", "rollout_converged", func(d *Deployment) {
			resource := certificate("cert-current", "", now, now.Add(time.Minute))
			resource.Certificate.Consumers[0].Condition = Condition{State: Unknown, Reason: CertificateConsumerInherited}
			d.Resources = append(d.Resources, resource)
		}},
		{"inherited certificate with stale delivery", "certificate_application_unverified", func(d *Deployment) {
			resource := certificate("cert-current", "", now.Add(-MaxAckAge-time.Second), now.Add(time.Minute))
			resource.Certificate.Consumers[0].Condition = Condition{State: Unknown, Reason: CertificateConsumerInherited}
			d.Resources = append(d.Resources, resource)
		}},
		{"inherited certificate with replaced issuance", "certificate_application_unverified", func(d *Deployment) {
			resource := certificate("cert-old", "", now, now.Add(time.Minute))
			resource.Certificate.Consumers[0].Condition = Condition{State: Unknown, Reason: CertificateConsumerInherited}
			d.Resources = append(d.Resources, resource)
		}},
		{"expired certificate delivery", "certificate_application_unverified", func(d *Deployment) {
			d.Resources = append(d.Resources, certificate("cert-current", "cert-current", now, now))
		}},
		{"stale certificate application", "certificate_application_unverified", func(d *Deployment) {
			d.Resources = append(d.Resources, certificate("cert-current", "cert-current", now.Add(-MaxAckAge-time.Second), now.Add(time.Minute)))
		}},
		{"pending resource", "resource_not_converged", func(d *Deployment) { d.Resources[0].Reconciliation.State = Pending }},
		{"failed smoke", "resource_health_unverified", func(d *Deployment) { d.Resources[0].Health.State = Unhealthy }},
		{"missing role resource", "role_resources_unverified", func(d *Deployment) { d.Resources = d.Resources[:1] }},
		{"old applied revision", "revision_not_applied", func(d *Deployment) { d.AppliedRevision = strings.Repeat("2", 40) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			d := healthy()
			test.change(&d)
			got := d.Evaluate(now, revision, digest)
			if got.Reason != test.reason || (got.State == Verified) != (test.reason == "rollout_converged") {
				t.Fatalf("verification = %+v, want reason %s", got, test.reason)
			}
		})
	}
}

// A running reconciler with a blocked candidate publishes fresh status, so
// its summary is a pending rollout with the block's reason, not the stale
// status of a reconciler that is down.
func TestBlockedCandidateIsNotDown(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d := Deployment{PublishedAt: now, ActiveRevision: strings.Repeat("a", 40),
		Release: Release{PinnedDigest: "sha256:" + strings.Repeat("b", 64)},
		Source:  Source{Condition: Condition{State: Unknown, Reason: BlockedReason}, Detail: "cause", CandidateRevision: strings.Repeat("c", 40)}}
	if got := d.Summarize(now); got != (Condition{State: Pending, Reason: BlockedReason}) {
		t.Fatalf("blocked candidate summarized as %+v", got)
	}
	if got := d.Summarize(now.Add(MaxAge + time.Second)); got.Reason != "status_stale" {
		t.Fatalf("a reconciler that stopped publishing reads as %+v", got)
	}
}

func TestDecodeVersionBoundsAndVerification(t *testing.T) {
	report := Deployment{SchemaVersion: SchemaVersion, ServerID: uuid.New(), ControllerID: uuid.New(),
		Project: "example", PublishedAt: time.Now(), Verification: &Condition{State: Verified, Reason: "untrusted_input"}}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := Decode(bytes.NewReader(data))
	if err != nil || decoded.Verification != nil || decoded.Project != report.Project {
		t.Fatalf("decode = %+v, %v", decoded, err)
	}
	for _, raw := range []string{
		"",
		"{}",
		strings.Replace(string(data), "\"schemaVersion\":1", "\"schemaVersion\":2", 1),
		string(data) + "\n{}",
		string(data) + strings.Repeat(" ", MaxBytes),
	} {
		if _, err := Decode(strings.NewReader(raw)); err == nil {
			t.Fatal("invalid report decoded successfully")
		}
	}
}

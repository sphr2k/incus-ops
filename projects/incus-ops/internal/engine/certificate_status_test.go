package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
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
			publisher.certificate(t.Context(), &item, active, nil, now)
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

func TestCertificateReadbackRequiresCurrentEvidenceFromEachConsumer(t *testing.T) {
	now := time.Now()
	rev := journal.Revision{Commit: strings.Repeat("a", 40), Generation: 3}
	st := state.WrapCore(inmem.NewState())
	issued := CertificateStatus{Revision: rev, Ready: true, Reason: "certificate_ready", Generation: "cert-current",
		NotAfter: now.Add(time.Hour), ObservedAt: now.Add(-time.Minute)}
	if err := st.Create(t.Context(), typed.NewResource[CertificateStatus, certStatusExtension](metadata(certStatusType, "edge"), issued)); err != nil {
		t.Fatal(err)
	}
	publisher := &statusPublisher{runtime: &Runtime{st: st}}
	consumer := func(member, delivered, applied string) deploymentstatus.CertificateConsumer {
		return deploymentstatus.CertificateConsumer{Instance: "gateway", Project: "example", Member: member, Scope: policy.ActivationLive,
			DeliveredGeneration: delivered, AppliedGeneration: applied, ObservedAt: now.Add(-time.Second), FreshUntil: now.Add(time.Minute),
			Condition: condition(deploymentstatus.Unknown, "certificate_application_unobserved")}
	}
	check := func(next deploymentstatus.CertificateConsumer, want string, converged bool) {
		t.Helper()
		item := configurationStatus(manifest.CertificateKind, manifest.Metadata{Name: "edge", Project: "example"})
		publisher.certificate(t.Context(), &item, rev, []deploymentstatus.CertificateConsumer{
			consumer("a", issued.Generation, issued.Generation), next,
		}, now)
		readback := item.Certificate
		if readback.Issuance.State != deploymentstatus.Verified || readback.IssuedGeneration != issued.Generation ||
			readback.Consumers[1].Reason != want || (item.AppliedRevision == rev.Commit) != converged {
			t.Fatalf("unexpected certificate readback: %+v", readback)
		}
	}
	check(consumer("b", "cert-old", "cert-old"), "certificate_delivery_pending", false)
	check(consumer("b", issued.Generation, "cert-old"), "certificate_application_pending", false)
	check(consumer("b", issued.Generation, ""), "certificate_application_pending", false)
	missing := consumer("b", "", "")
	missing.ObservedAt = time.Time{}
	check(missing, "certificate_application_unobserved", false)
	check(consumer("b", issued.Generation, issued.Generation), "certificate_application_observed", true)
}

func TestCertificateObservationRequiresCurrentBrokerAndIncarnation(t *testing.T) {
	now := time.Now()
	policyRev := policy.Revision{Epoch: uuid.New(), Generation: 2, Hash: strings.Repeat("b", 64)}
	sample := &certificateObservation{resource: uuid.New(), session: uuid.New(), revision: policyRev,
		observedAt: now.Add(-time.Second), freshUntil: now.Add(time.Minute)}
	entry := journal.Entry{Launch: &journal.Launch{ResourceID: sample.resource}}
	current := certificateFence{session: sample.session, revision: policyRev}

	if sample.current(entry, certificateFence{}, now) ||
		sample.current(entry, certificateFence{session: uuid.New(), revision: policyRev}, now) ||
		sample.current(journal.Entry{Launch: &journal.Launch{ResourceID: uuid.New()}}, current, now) ||
		sample.current(entry, current, now.Add(deploymentstatus.MaxAckAge)) {
		t.Fatal("an unavailable, replaced or stale member satisfied the certificate fence")
	}
	if !sample.current(entry, current, now) {
		t.Fatal("the current enrolled broker's fresh observation did not satisfy the fence")
	}
}

func TestResourceReadbackWithdrawsCertificateEvidenceForLostMemberAndReplacedInstance(t *testing.T) {
	ctx := t.Context()
	fake := newFakeMembers(t, true)
	client, err := incusapi.Connect(ctx, fake.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	st := state.WrapCore(inmem.NewState())
	members := memberFixture()
	set := clusterSet(t, instanceDoc("app", "node-b", ", powerState: Running"))
	set.Certificates = []manifest.Certificate{{Metadata: manifest.Metadata{Name: "edge", Project: "lab"}}}
	g, err := compileMembers(set, members)
	if err != nil {
		t.Fatal(err)
	}
	key := instanceKey("app")
	id := nativeID(key)
	n := g.nodes[id]
	n.certificates = []certificateUse{{name: "edge", scope: policy.ActivationLive}}
	g.nodes[id] = n
	marker := journal.Marker{Controller: uuid.New(), Source: uuid.New(), Resource: uuid.New(), Desired: journal.Hash([]byte("desired"))}
	nativeUUID := uuid.NewString()
	config := marker.Values()
	config["volatile.uuid"] = nativeUUID
	instance := api.Instance{InstancePut: api.InstancePut{Config: config}, Name: key.Name, Project: key.Project,
		LastUsedAt: time.Now().Add(-time.Hour),
		Type:       string(api.InstanceTypeContainer), StatusCode: api.Running, Location: members[1].Name}
	target := n.observation()
	observedInstanceAt(t, st, target)
	publishInventory := func(instance api.Instance) {
		t.Helper()
		fake.mu.Lock()
		fake.instances[key.Name] = &instance
		fake.mu.Unlock()
		digest, err := observer.InstanceDigest(instance)
		if err != nil {
			t.Fatal(err)
		}
		item, err := st.Get(ctx, target.Pointer())
		if err != nil {
			t.Fatal(err)
		}
		spec := item.(*observer.ObservedInstance).TypedSpec()
		spec.Power, spec.Digest = api.Running, digest
		if err := st.Update(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	publishInventory(instance)

	now := time.Now()
	rev := journal.Revision{Commit: strings.Repeat("a", 40), Generation: 3}
	policyRev := policy.Revision{Epoch: uuid.New(), Generation: 2, Hash: strings.Repeat("b", 64)}
	session := uuid.New()
	generations := policy.CertificateGenerations{Live: map[string]string{"edge": "cert-current"}}
	issuance := CertificateStatus{Revision: rev, Ready: true, Reason: "certificate_ready", Generation: "cert-current",
		NotAfter: now.Add(time.Hour), ObservedAt: now}
	if err := st.Create(ctx, typed.NewResource[CertificateStatus, certStatusExtension](metadata(certStatusType, "edge"), issuance)); err != nil {
		t.Fatal(err)
	}
	observation := &certificateObservation{
		resource: marker.Resource, session: session, revision: policyRev, observedAt: now,
		freshUntil: now.Add(time.Minute), delivered: generations,
	}
	action := actionStatus{Revision: rev, Ready: true}
	if err := st.Create(ctx, typed.NewResource[actionStatus, statusExtension](metadata(statusType, id), action)); err != nil {
		t.Fatal(err)
	}
	launch := journal.Launch{ResourceID: marker.Resource}
	entry := journal.Entry{Applied: &journal.Applied{Marker: marker, NativeUUID: nativeUUID}, Launch: &launch,
		CertificateApplication: &journal.CertificateRunEvidence{
			Launch: launch, NativeUUID: nativeUUID, StartedAt: instance.LastUsedAt, Generations: generations,
		}}
	entries := map[manifest.Identity]journal.Entry{key: entry}
	publisher := &statusPublisher{runtime: &Runtime{client: client, st: st}, project: key.Project}
	fences := map[string]certificateFence{n.memberID(): {session: session, revision: policyRev}}
	var inherited *journal.InheritedCertificateRuns
	check := func(fences map[string]certificateFence, want string) deploymentstatus.Resource {
		t.Helper()
		resources, _ := publisher.resources(ctx, sourceSpec{Revision: rev, Fresh: true, graph: g}, set, entries, fences, inherited, func(context.Context, string, journal.Entry, certificateFence) *certificateObservation {
			return observation
		})
		for _, resource := range resources {
			if resource.Kind == string(manifest.CertificateKind) {
				consumers := resource.Certificate.Consumers
				if len(consumers) != 1 || consumers[0].Member != members[1].Name || consumers[0].State != want {
					t.Fatalf("consumer readback = %+v, want %s on %s", consumers, want, members[1].Name)
				}
				return resource
			}
		}
		t.Fatal("declared certificate is missing from readback")
		return deploymentstatus.Resource{}
	}
	check(fences, deploymentstatus.Verified)
	check(nil, deploymentstatus.Unknown)
	check(fences, deploymentstatus.Verified)
	startedAt := instance.LastUsedAt
	instance.LastUsedAt = time.Now()
	publishInventory(instance)
	check(fences, deploymentstatus.Pending)
	instance.LastUsedAt = startedAt
	publishInventory(instance)

	entry.CertificateApplication = nil
	entries[key] = entry
	inherited = &journal.InheritedCertificateRuns{Runs: map[string]journal.CertificateRunEvidence{launch.BindingID: {
		Launch: launch, NativeUUID: nativeUUID, StartedAt: instance.LastUsedAt, Generations: generations,
	}}}
	resource := check(fences, deploymentstatus.Unknown)
	if resource.Certificate.Consumers[0].Reason != deploymentstatus.CertificateConsumerInherited ||
		resource.Certificate.Consumers[0].AppliedGeneration != "" || resource.AppliedRevision != rev.Commit {
		t.Fatalf("inherited start did not converge without claiming application: %+v", resource.Certificate)
	}
	instance.LastUsedAt = time.Now()
	publishInventory(instance)
	if resource := check(fences, deploymentstatus.Pending); resource.AppliedRevision != "" {
		t.Fatal("a restart of the same native instance inherited the previous start's exemption")
	}
	instance.Config = marker.Values()
	instance.Config["volatile.uuid"] = uuid.NewString()
	publishInventory(instance)
	check(fences, deploymentstatus.Unknown)

	stopped := *n.instance
	stopped.Spec.PowerState = "Stopped"
	n.instance = &stopped
	g.nodes[id] = n
	check(nil, deploymentstatus.NotApplicable)
	stopped.Spec.PowerState = "Unmanaged"
	check(nil, deploymentstatus.NotApplicable)
}

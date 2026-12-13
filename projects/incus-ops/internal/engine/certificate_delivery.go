package engine

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// certificateObservation is an immutable sample from one authorized binding.
type certificateObservation struct {
	resource   uuid.UUID
	session    uuid.UUID
	revision   policy.Revision
	observedAt time.Time
	freshUntil time.Time
	delivered  policy.CertificateGenerations
}

type certificateFence struct {
	session  uuid.UUID
	revision policy.Revision
}

// certificateReader observes each relevant broker once per deployment sample.
type certificateReader func(context.Context, string, journal.Entry, certificateFence) *certificateObservation

func (p *statusPublisher) certificateReader() certificateReader {
	type brokerSample struct {
		launch *boundLauncher
		status *pb.BrokerStatus
	}
	samples := make(map[string]brokerSample)
	return func(ctx context.Context, member string, entry journal.Entry, fence certificateFence) *certificateObservation {
		if p.queue == nil || entry.Launch == nil || fence.session == uuid.Nil {
			return nil
		}
		sample, sampled := samples[member]
		if !sampled {
			if launch, err := p.queue.launcherFor(member); err == nil && launch != nil && launch.material != nil {
				if status, err := launch.rpc.GetStatus(ctx); err == nil {
					sample = brokerSample{launch: launch, status: status}
				}
			}
			samples[member] = sample
		}
		if sample.status == nil || sample.status.GetSession() != fence.session.String() {
			return nil
		}
		binding := policy.Binding{ID: entry.Launch.BindingID, ResourceID: entry.Launch.ResourceID}
		issued, known := sample.launch.material.issuedFor(fence.revision, binding)
		if !known {
			return nil
		}
		now := time.Now()
		readiness, err := issued.observe(sample.status, sample.launch.rpc.Scope(), binding, now)
		if err != nil {
			return nil
		}

		return &certificateObservation{resource: binding.ResourceID, session: fence.session, revision: fence.revision,
			observedAt: time.Unix(0, sample.status.GetObservedAtUnixNano()), freshUntil: readiness.FreshUntil, delivered: readiness.Certificates}
	}
}

func (observation *certificateObservation) current(entry journal.Entry, fence certificateFence, now time.Time) bool {
	return observation != nil && entry.Launch != nil && entry.Pending == nil &&
		entry.Launch.ResourceID == observation.resource &&
		fence.session != uuid.Nil && fence.session == observation.session && fence.revision == observation.revision &&
		!observation.observedAt.IsZero() && !observation.observedAt.After(now) &&
		now.Sub(observation.observedAt) <= deploymentstatus.MaxAckAge && now.Before(observation.freshUntil)
}

func certificateConsumer(n node, use certificateUse, observation *certificateObservation,
	applied, inherited policy.CertificateGenerations,
) deploymentstatus.CertificateConsumer {
	consumer := deploymentstatus.CertificateConsumer{
		Project: n.key.Project, Instance: n.key.Name, Member: n.member.Name, Scope: use.scope,
		Condition: condition(deploymentstatus.Unknown, "certificate_application_unobserved"),
	}
	switch n.instance.Spec.PowerState {
	case "Stopped":
		consumer.Condition = condition(deploymentstatus.NotApplicable, deploymentstatus.CertificateConsumerStopped)
		return consumer
	case "Unmanaged":
		consumer.Condition = condition(deploymentstatus.NotApplicable, deploymentstatus.CertificateConsumerUnmanaged)
		return consumer
	}
	if observation == nil {
		return consumer
	}
	consumer.DeliveredGeneration = certificateGeneration(observation.delivered, use)
	consumer.AppliedGeneration = certificateGeneration(applied, use)
	consumer.ObservedAt, consumer.FreshUntil = observation.observedAt, observation.freshUntil
	if consumer.AppliedGeneration == "" && consumer.DeliveredGeneration != "" &&
		consumer.DeliveredGeneration == certificateGeneration(inherited, use) {
		consumer.Condition = condition(deploymentstatus.Unknown, deploymentstatus.CertificateConsumerInherited)
	}
	return consumer
}

func certificateGeneration(generations policy.CertificateGenerations, use certificateUse) string {
	if use.scope == policy.ActivationLive {
		return generations.Live[use.name]
	}
	return generations.Restart[use.name]
}

func evaluateCertificateConsumer(consumer *deploymentstatus.CertificateConsumer, issued string) {
	if !consumer.ApplicationRequired() {
		return
	}
	switch {
	case issued == "":
		consumer.Condition = condition(deploymentstatus.Pending, "certificate_issuance_unverified")
	case consumer.ObservedAt.IsZero():
		return
	case consumer.DeliveredGeneration != issued:
		consumer.Condition = condition(deploymentstatus.Pending, "certificate_delivery_pending")
	case consumer.Reason == deploymentstatus.CertificateConsumerInherited:
		return
	case consumer.AppliedGeneration != issued:
		consumer.Condition = condition(deploymentstatus.Pending, "certificate_application_pending")
	default:
		consumer.Condition = condition(deploymentstatus.Verified, "certificate_application_observed")
	}
}

type certificateUse struct {
	name  string
	scope string
}

// certificateUses lists the certificates used by the compiled binding. A
// single certificate can provide several projections in the same scope.
func certificateUses(binding *manifest.InstanceBinding) []certificateUse {
	var uses []certificateUse
	add := func(selector, scope string) {
		for name := range binding.Outputs[selector].CertificateNames {
			uses = append(uses, certificateUse{name, scope})
		}
	}
	for _, selector := range binding.Env {
		add(selector, policy.ActivationRestart)
	}
	for target, selector := range binding.Files {
		scope := policy.ActivationRestart
		if binding.FileActivations[target] == policy.ActivationLive {
			scope = policy.ActivationLive
		}
		add(selector, scope)
	}
	slices.SortFunc(uses, func(a, b certificateUse) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.scope, b.scope))
	})
	return slices.Compact(uses)
}

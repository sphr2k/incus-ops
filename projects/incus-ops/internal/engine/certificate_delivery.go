package engine

import (
	"cmp"
	"slices"
	"time"

	"github.com/google/uuid"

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
	applied    policy.CertificateGenerations
}

type certificateFence struct {
	session  uuid.UUID
	revision policy.Revision
}

func (observation *certificateObservation) current(entry journal.Entry, fence certificateFence, now time.Time) bool {
	return observation != nil && entry.Launch != nil && entry.Pending == nil &&
		entry.Launch.ResourceID == observation.resource &&
		fence.session != uuid.Nil && fence.session == observation.session && fence.revision == observation.revision &&
		!observation.observedAt.IsZero() && !observation.observedAt.After(now) &&
		now.Sub(observation.observedAt) <= deploymentstatus.MaxAckAge && now.Before(observation.freshUntil)
}

func certificateConsumer(n node, use certificateUse, observation *certificateObservation,
	inherited policy.CertificateGenerations,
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
	consumer.AppliedGeneration = certificateGeneration(observation.applied, use)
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

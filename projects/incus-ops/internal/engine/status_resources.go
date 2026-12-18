package engine

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/managementplan"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/ownership"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func (p *statusPublisher) resources(ctx context.Context, active sourceSpec, set manifest.Set, entries map[manifest.Identity]journal.Entry,
	fences map[string]certificateFence, inherited *journal.InheritedCertificateRuns, readCertificate certificateReader,
) ([]deploymentstatus.Resource, map[manifest.Identity]journal.Entry) {
	if set.Count()+len(entries) > maxStatusResources {
		return nil, nil
	}
	g := active.graph
	result := make([]deploymentstatus.Resource, 0, set.Count())
	byIdentity := make(map[manifest.Identity]deploymentstatus.Condition, len(g.nodes))
	instances, err := p.runtime.client.ListInstances(ctx)
	live := make(map[string]*api.Instance, len(instances))
	if err == nil {
		for i := range instances {
			live[instances[i].Name] = &instances[i]
		}
	}
	certificateConsumers := make(map[string][]deploymentstatus.CertificateConsumer)
	for id, n := range g.nodes {
		entry := entries[n.key]
		action := p.action(ctx, id, active.Revision)
		instance := live[n.key.Name]
		item := p.nativeResource(ctx, active, id, n, entry, action, instance, err == nil)
		if len(n.certificates) > 0 {
			var observation *certificateObservation
			if readCertificate != nil && item.Observed.State == "Present" && item.Observed.Power == "Running" &&
				currentBoundRun(n, entry, instance) {
				fence := fences[n.memberID()]
				observation = readCertificate(ctx, n.memberID(), entry, fence)
				if !observation.current(entry, fence, time.Now()) {
					observation = nil
				}
			}
			var applied policy.CertificateGenerations
			if previous := entry.CertificateApplication; observation != nil && previous != nil && matchesCertificateRun(*previous, entry, instance) {
				applied = previous.Generations
			}
			legacy := inheritedGenerations(inherited, n, entry, instance)
			for _, use := range n.certificates {
				certificateConsumers[use.name] = append(certificateConsumers[use.name], certificateConsumer(n, use, observation, applied, legacy))
			}
		}
		byIdentity[n.key] = item.Reconciliation
		result = append(result, item)
	}
	absent := make(map[manifest.Identity]journal.Entry)
	evidence := orphanEvidence{ctx: ctx, native: p.runtime.client, project: p.project, source: active}
	for key, entry := range entries {
		if _, exists := g.nodes[nativeID(key)]; exists || key.Project != p.project ||
			entry.Applied == nil {
			continue
		}
		item := resourceStatus(key.Kind, key.Name, key.Project, key.Pool, false)
		item.Member = key.Member
		target, known := g.observationOf(key, func() string { return recordedMember(entry) })
		item.Observed, _ = p.observed(ctx, target, known)
		item.Retained = entry.Applied != nil && entry.Applied.Retained
		if item.Retained && item.Observed.State == "Present" && p.retainedPresent(ctx, entry) {
			item.Reconciliation = condition(deploymentstatus.Verified, "resource_retained")
			item.Diff = deploymentstatus.Diff{State: deploymentstatus.NotApplicable, Reason: "resource_retained"}
		} else if entry.Launch == nil && orphanObservedMissing(key, err, live, item.Observed.State) && p.orphanAbsent(ctx, &evidence, entry) {
			reason := deploymentstatus.AbsentOrphanReason
			if key.Kind == manifest.StorageVolumeKind {
				reason = deploymentstatus.AbsentVolumeReason
			}
			item.Reconciliation = condition(deploymentstatus.Verified, reason)
			item.Diff = deploymentstatus.Diff{State: deploymentstatus.NotApplicable, Reason: reason}
			absent[key] = entry
		} else {
			item.Reconciliation = condition(deploymentstatus.Pending, "retirement_unverified")
		}
		result = append(result, item)
	}
	for _, declaration := range set.Configurations {
		result = append(result, configurationStatus(manifest.ConfigurationKind, declaration.Metadata))
	}
	for _, declaration := range set.Certificates {
		item := configurationStatus(manifest.CertificateKind, declaration.Metadata)
		p.certificate(ctx, &item, active.Revision, certificateConsumers[item.Name], time.Time{})
		result = append(result, item)
	}
	for _, declaration := range set.Providers {
		item := configurationStatus(manifest.SecretProviderKind, declaration.Metadata)
		p.provider(&item, declaration.Spec, active.Revision, time.Now())
		result = append(result, item)
	}
	for _, provider := range set.DNSProviders {
		item := configurationStatus(manifest.DNSProviderKind, provider.Metadata)
		item.Reconciliation = condition(deploymentstatus.Pending, "dns_waiting_for_observation")
		if observed, err := p.runtime.st.Get(ctx, metadata(dnsStatusType, provider.Metadata.Name)); err == nil {
			current := observed.(*dnsResource).TypedSpec()
			if current.Revision == active.Revision.Commit && !current.ObservedAt.IsZero() && time.Since(current.ObservedAt) <= 2*time.Minute {
				item.Reconciliation.Reason = current.Reason
				if current.Reason == "dns_ready" || current.Reason == "dns_idle" {
					item.Reconciliation.State = deploymentstatus.Verified
				}
			}
		}
		result = append(result, item)
	}
	if set.IncusOps != nil {
		result = append(result, configurationStatus(manifest.IncusOpsKind, set.IncusOps.Metadata))
	}
	for i := range result {
		if result[i].Accepted {
			result[i].AcceptedRevision = active.Revision.Commit
		}
	}
	slices.SortFunc(result, func(a, b deploymentstatus.Resource) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Project, b.Project), cmp.Compare(a.Pool, b.Pool), cmp.Compare(a.Name, b.Name),
			cmp.Compare(a.Member, b.Member))
	})
	return result, absent
}

func (p *statusPublisher) retainedPresent(ctx context.Context, entry journal.Entry) bool {
	var native orphanInventory = p.runtime.client
	if p.queue != nil && p.queue.clustered() {
		writer, err := p.queue.writerOn(ctx, entryMember(entry))
		if err != nil {
			return false
		}
		native = writer
	}
	applied := entry.Applied
	key := entry.Key
	var config api.ConfigMap
	switch key.Kind {
	case manifest.InstanceKind:
		live, etag, err := native.GetInstance(ctx, key.Name)
		if err != nil || live == nil || !incusapi.ExactETag(etag) ||
			live.Name != key.Name || (live.Project != "" && live.Project != key.Project) ||
			(applied.NativeUUID != "" && live.Config["volatile.uuid"] != applied.NativeUUID) {
			return false
		}
		config = live.Config
	case manifest.StorageVolumeKind:
		live, etag, err := native.GetCustomVolume(ctx, key.Pool, key.Name)
		if err != nil || live == nil || !incusapi.ExactETag(etag) || live.Name != key.Name ||
			(applied.VolumeCreatedAt != "" && live.CreatedAt.UTC().Format(time.RFC3339Nano) != applied.VolumeCreatedAt) {
			return false
		}
		config = live.Config
	default:
		return false
	}
	marker, err := journal.ReadMarker(config)
	return err == nil && marker == applied.Marker
}

func orphanObservedMissing(key manifest.Identity, listErr error, live map[string]*api.Instance, state string) bool {
	if state != "Missing" {
		return false
	}
	switch key.Kind {
	case manifest.InstanceKind:
		return listErr == nil && live[key.Name] == nil
	case manifest.StorageVolumeKind:
		return key.Pool != ""
	default:
		return false
	}
}

func resourceStatus(kind manifest.Kind, name, project, pool string, accepted bool) deploymentstatus.Resource {
	return deploymentstatus.Resource{
		Kind: string(kind), Name: name, Project: project, Pool: pool, Accepted: accepted,
		Observed:       deploymentstatus.Observed{State: deploymentstatus.Unknown},
		Reconciliation: condition(deploymentstatus.Pending, "action_pending"),
		Health:         condition(deploymentstatus.NotApplicable, "no_application_probe"),
		Diff:           deploymentstatus.Diff{State: deploymentstatus.Unknown, Reason: "managed_fields_unverified"},
	}
}

func configurationStatus(kind manifest.Kind, metadata manifest.Metadata) deploymentstatus.Resource {
	item := resourceStatus(kind, metadata.Name, metadata.Project, "", true)
	item.Desired = &deploymentstatus.Desired{}
	item.Observed.State = deploymentstatus.NotApplicable
	item.Reconciliation = condition(deploymentstatus.Verified, "configuration_accepted")
	item.Diff = deploymentstatus.Diff{State: deploymentstatus.NotApplicable, Reason: "no_direct_native_resource"}
	return item
}

// provider replaces the acceptance of a SecretProvider declaration with what
// the reconciler's last read of that source showed. A provider nothing reads
// stays accepted: there is no evidence either way, and nothing depends on it.
func (p *statusPublisher) provider(item *deploymentstatus.Resource, spec manifest.SecretProviderSpec, rev journal.Revision, now time.Time) {
	if p.runtime.authority == nil {
		return
	}
	var source policy.ProviderSource
	switch {
	case spec.LocalFile != nil:
		local := policy.LocalSource(*spec.LocalFile)
		source.LocalFile = &local
	case spec.Doppler != nil:
		source.Doppler = &policy.DopplerSource{Project: spec.Doppler.Project, Config: spec.Doppler.Config}
	}
	read, ok := p.runtime.authority.LastRead(source)
	item.Reconciliation = providerCondition(read, ok, now)
	if item.Reconciliation.State == deploymentstatus.Verified && ok {
		item.AppliedRevision = rev.Commit
	}
}

// providerMaxAge bounds how long a read speaks for a provider. Material is
// renewed at half of its freshness window, which is at most the default
// refresh interval.
const providerMaxAge = 2 * manifest.DefaultRefreshInterval

func providerCondition(read material.SourceRead, known bool, now time.Time) deploymentstatus.Condition {
	switch {
	case !known:
		return condition(deploymentstatus.Verified, "provider_unread")
	case errors.Is(read.Err, material.ErrSourceDenied) || errors.Is(read.Err, material.ErrSourceMissing):
		return condition(deploymentstatus.Unhealthy, "provider_denied")
	case read.Err != nil:
		return condition(deploymentstatus.Pending, "provider_unavailable")
	case now.Sub(read.At) > providerMaxAge:
		return condition(deploymentstatus.Pending, "provider_read_stale")
	default:
		return condition(deploymentstatus.Verified, "provider_read")
	}
}

// certificate publishes issuance independently of delivery and application
// to the consumers in the current accepted declaration.
func (p *statusPublisher) certificate(ctx context.Context, item *deploymentstatus.Resource, rev journal.Revision,
	consumers []deploymentstatus.CertificateConsumer, now time.Time,
) {
	lifecycle := &deploymentstatus.CertificateLifecycle{
		Issuance:  condition(deploymentstatus.Pending, "certificate_unobserved"),
		Consumers: consumers,
	}
	if observed, err := p.runtime.st.Get(ctx, metadata(certStatusType, item.Name)); err == nil {
		status := observed.(*certStatusResource).TypedSpec()
		if now.IsZero() {
			now = time.Now()
		}
		switch {
		case status.Revision != rev || status.ObservedAt.IsZero() || status.ObservedAt.After(now) ||
			now.Sub(status.ObservedAt) > 2*certSyncInterval:
			lifecycle.Issuance = condition(deploymentstatus.Pending, "certificate_status_stale")
		case status.Reason == "certificate_issuance_failed" || status.Reason == certRevocationFailed:
			lifecycle.Issuance = condition(deploymentstatus.Unhealthy, status.Reason)
		case !status.Ready:
			lifecycle.Issuance = condition(deploymentstatus.Pending, status.Reason)
		case !now.Before(status.NotAfter):
			lifecycle.NotAfter, lifecycle.ObservedAt = status.NotAfter, status.ObservedAt
			lifecycle.Issuance = condition(deploymentstatus.Unhealthy, "certificate_expired")
		default:
			lifecycle.NotAfter, lifecycle.ObservedAt = status.NotAfter, status.ObservedAt
			lifecycle.IssuedGeneration = status.Generation
			lifecycle.Issuance = condition(deploymentstatus.Verified, status.Reason)
		}
	}
	slices.SortFunc(consumers, func(a, b deploymentstatus.CertificateConsumer) int {
		return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.Instance, b.Instance), cmp.Compare(a.Member, b.Member),
			cmp.Compare(a.Scope, b.Scope))
	})
	item.Reconciliation = lifecycle.Issuance
	for i := range consumers {
		evaluateCertificateConsumer(&consumers[i], lifecycle.IssuedGeneration)
		if item.Reconciliation.State == deploymentstatus.Verified && consumers[i].Reason == deploymentstatus.CertificateConsumerInherited {
			item.Reconciliation.Reason = "certificate_inherited_consumers_unobserved"
		}
		if lifecycle.Issuance.State == deploymentstatus.Verified && consumers[i].ApplicationRequired() &&
			consumers[i].State != deploymentstatus.Verified && consumers[i].Reason != deploymentstatus.CertificateConsumerInherited {
			item.Reconciliation = condition(deploymentstatus.Pending, "certificate_consumers_pending")
			item.Diff = deploymentstatus.Diff{State: deploymentstatus.Unknown, Reason: "certificate_application_unverified"}
		}
	}
	item.Certificate = lifecycle
	if item.Reconciliation.State == deploymentstatus.Verified {
		item.AppliedRevision = rev.Commit
	}
}

func (p *statusPublisher) nativeResource(ctx context.Context, active sourceSpec, id resource.ID, n node, entry journal.Entry,
	action actionStatus, live *api.Instance, inventoryOK bool,
) deploymentstatus.Resource {
	item := resourceStatus(n.key.Kind, n.key.Name, n.key.Project, n.key.Pool, true)
	item.Member = n.key.Member
	item.Desired = sanitizedDesired(n)
	var observedVersion uint64
	item.Observed, observedVersion = p.observed(ctx, n.observation(), true)
	item.Reconciliation = condition(deploymentstatus.Pending, action.Reason)
	item.Reconciliation.Detail = action.Detail
	item.Detail = action.Detail
	item.Actionable = action.Actionable
	item.NextStep = action.NextStep
	if !item.Actionable && item.NextStep == "" {
		item.Actionable, item.NextStep = defaultNextStep(action.Reason)
	}
	item.Retained = entry.Applied != nil && entry.Applied.Retained
	// Delivery evidence belongs to the action that observed it; an action of
	// another revision carries none.
	item.Configuration = action.Configuration
	item.Health = p.health(ctx, active, id, n, live)
	if n.instance != nil && inventoryOK {
		target := n
		if action.Ready && action.Reason == statusReason(errRevoked) && live != nil {
			instance := reconcile.RevokedInstance(*n.instance, live, entry.Launch)
			target.instance = &instance
		}
		item.Diff = p.instanceDiff(ctx, target, entry, live, active.graph.managementRole(n.key))
		// Native data may change ahead of the COSI invalidation stream.
		// This fence prevents using an older successful action against it.
		if live != nil && item.Observed.State == "Present" {
			digest, err := observer.InstanceDigest(*live)
			if err != nil || item.Observed.Digest != hex.EncodeToString(digest[:]) || item.Observed.Power != live.StatusCode.String() {
				item.Observed = deploymentstatus.Observed{State: "Stale"}
			}
		}
	} else if n.volume != nil {
		item.Diff = p.volumeDiff(ctx, n, entry, &item.Observed)
	}
	if !postconditionVerified(active.Fresh, action, item.Observed.State, observedVersion, item.Diff.State) {
		if action.Ready {
			item.Reconciliation = condition(deploymentstatus.Pending, "postcondition_unverified")
		}
		if item.Reconciliation.Reason != "instance_exited_after_start" &&
			n.instance != nil && item.Observed.State == "Present" && item.Observed.Power == "Stopped" &&
			(len(n.files) > 0 || len(n.instance.Spec.ConfigurationRefs) > 0 || n.bound) &&
			(entry.Applied == nil || len(n.liveFileDevices()) == 0) {
			unappliedMsg := "Configuration/ops-file-* devices not yet applied; instance remains Stopped until binding/configuration converges"
			if item.Detail == "" {
				item.Detail = unappliedMsg
			} else if !strings.Contains(item.Detail, "ops-file-*") {
				item.Detail = item.Detail + "; " + unappliedMsg
			}
			if item.NextStep == "" {
				item.NextStep = "Do not start the instance manually or remove its entrypoint; resolve the blocking secret/configuration dependency first."
			}
		}
		return item
	}
	item.Reconciliation = condition(deploymentstatus.Verified, "postcondition_verified")
	item.AppliedRevision = active.Revision.Commit
	return item
}

// postconditionVerified reports whether a resource is applied at the active
// revision: its action for that revision succeeded and the native state read
// for this sample matches the desired state. The diff against that read is
// the evidence. Whether the observer republished the resource since the
// action ran does not matter; in cluster mode a network refresh or another
// member's event republishes unchanged resources all the time.
func postconditionVerified(fresh bool, action actionStatus, observed string, observedVersion uint64, diff string) bool {
	return fresh && action.Ready && observed == "Present" && observedVersion != 0 && diff == "InSync"
}

func (p *statusPublisher) action(ctx context.Context, id resource.ID, rev journal.Revision) actionStatus {
	item, err := p.runtime.st.Get(ctx, metadata(statusType, id))
	if err != nil {
		return actionStatus{Reason: "action_pending"}
	}
	current := *item.(*statusResource).TypedSpec()
	if current.Revision != rev {
		return actionStatus{Reason: "action_stale"}
	}
	if current.Reason == "" {
		current.Reason = "action_pending"
	}
	return current
}

// observed reads back target. An unknown member, like missing coverage,
// leaves the state Unknown rather than Missing.
func (p *statusPublisher) observed(ctx context.Context, target observer.Key, known bool) (deploymentstatus.Observed, uint64) {
	if !known || !p.covered(ctx, target.Scope) {
		return deploymentstatus.Observed{State: deploymentstatus.Unknown}, 0
	}
	value, err := p.runtime.st.Get(ctx, target.Pointer())
	if state.IsNotFoundError(err) {
		return deploymentstatus.Observed{State: "Missing"}, 0
	}
	if err != nil {
		return deploymentstatus.Observed{State: deploymentstatus.Unknown}, 0
	}
	observed := deploymentstatus.Observed{State: "Present"}
	switch item := value.(type) {
	case *observer.ObservedInstance:
		value := item.TypedSpec()
		observed.Type, observed.Power = value.InstanceType, value.Power.String()
		observed.Digest = hex.EncodeToString(value.Digest[:])
	case *observer.ObservedVolume:
		value := item.TypedSpec()
		observed.Type, observed.Digest = value.ContentType, hex.EncodeToString(value.Digest[:])
	default:
		return deploymentstatus.Observed{State: deploymentstatus.Unknown}, 0
	}
	return observed, value.Metadata().Version().Value()
}

func (p *statusPublisher) health(ctx context.Context, active sourceSpec, id resource.ID, n node, live *api.Instance) deploymentstatus.Condition {
	if n.instance == nil || n.instance.Spec.Health == nil || n.instance.Spec.Health.Mode != "TCP" {
		return condition(deploymentstatus.NotApplicable, "no_application_probe")
	}
	if n.instance.Spec.PowerState == "Stopped" {
		return condition(deploymentstatus.NotApplicable, "instance_intentionally_stopped")
	}
	item, err := p.runtime.st.Get(ctx, metadata(healthType, id))
	if err != nil {
		return condition(deploymentstatus.Unknown, "application_probe_missing")
	}
	current := item.(*healthResource).TypedSpec()
	if current.Mode != "TCP" || current.Revision != active.Revision || current.ObservedAt.IsZero() ||
		live == nil || current.ObservedAt.Before(live.LastUsedAt) || time.Since(current.ObservedAt) > 30*time.Second {
		return condition(deploymentstatus.Unknown, "application_probe_stale")
	}
	switch current.Status {
	case "Up":
		return condition(deploymentstatus.Verified, "application_probe_passed")
	case "Down":
		return condition(deploymentstatus.Unhealthy, "application_probe_failed")
	default:
		return condition(deploymentstatus.Unknown, "application_probe_unavailable")
	}
}

func sanitizedDesired(n node) *deploymentstatus.Desired {
	item := &deploymentstatus.Desired{}
	for _, requirement := range n.requires {
		item.Dependencies = append(item.Dependencies, requirement.Kind+"/"+requirement.Name)
	}
	slices.Sort(item.Dependencies)
	if n.instance != nil {
		s := n.instance.Spec
		item.InstanceType, item.PowerState, item.RootLifecycle = string(s.Incus.Type), s.PowerState, s.RootLifecycle
		item.UpdatePolicy, item.DeletionPolicy = s.UpdatePolicy, s.DeletionPolicy
		item.AllowRestart = s.AllowRestart
		if s.Incus.Architecture != nil {
			item.Architecture = *s.Incus.Architecture
		}
		if s.Incus.Profiles != nil {
			item.Profiles = slices.Clone(*s.Incus.Profiles)
		}
		if s.Health != nil {
			item.HealthMode = s.Health.Mode
		}
		if s.Incus.Config != nil {
			item.Config = make(map[string]string)
			for _, name := range []string{"boot.autostart", "boot.autorestart", "security.protection.delete", "security.secureboot"} {
				if value := (*s.Incus.Config)[name]; value == "true" || value == "false" {
					item.Config[name] = value
				}
			}
		}
	}
	if n.volume != nil {
		item.ContentType, item.DeletionPolicy = n.volume.Spec.Incus.ContentType, n.volume.Spec.DeletionPolicy
	}
	return item
}

func (p *statusPublisher) instanceDiff(ctx context.Context, n node, entry journal.Entry, live *api.Instance, managementRole bool) deploymentstatus.Diff {
	if live == nil {
		return deploymentstatus.Diff{State: "Missing", Reason: "native_instance_missing"}
	}
	if managementRole {
		// The same decision as the reconciler's role handler. The live
		// instance is read by name from the project inventory.
		role := managementplan.Role{Name: live.Name, Project: live.Project, Owner: p.binding.Controller,
			Identity: p.runtime.source.managementIdentity}
		decision := role.Runtime(live, n.instance.Spec.Incus.Config)
		if !decision.Ready() {
			return deploymentstatus.Diff{State: "Drifted", Reason: "management_identity_mismatch"}
		}
		if len(decision.Limits) != 0 {
			fields := make([]string, 0, len(decision.Limits))
			for _, change := range decision.Limits {
				fields = append(fields, "config."+change.Key)
			}
			return deploymentstatus.Diff{State: "Drifted", Reason: "managed_fields_differ", Fields: fields}
		}
		return deploymentstatus.Diff{State: "InSync", Reason: "management_identity_matched"}
	}
	if !markerMatches(live.Config, entry) {
		return deploymentstatus.Diff{State: "Blocked", Reason: "ownership_conflict"}
	}
	source, err := reconcile.InstanceRootSource(*n.instance, n.diskImage)
	if err != nil {
		return deploymentstatus.Diff{State: deploymentstatus.Unknown, Reason: "root_source_unverified"}
	}
	if source != "" && source != entry.Applied.RootSource {
		fields := []string{"source"}
		if _, eligible := reconcile.RootRebuildCandidate(n.instance.Spec, n.key.Name, entry.Applied, live, p.runtime.allowPower); n.diskImage != nil || !eligible {
			return deploymentstatus.Diff{State: "Blocked", Reason: statusReason(reconcile.ErrImageChanged), Fields: fields}
		}
		return deploymentstatus.Diff{State: deploymentstatus.Unknown, Reason: "image_rebuild_preflight_pending", Fields: fields}
	}
	target := p.readOnlyFileDevices(n)
	desired := *target.instance
	launchChanged := false
	launchIdentity := n.bound && n.binding != nil && (len(n.binding.Files) > 0 || len(n.binding.MountRoots) > 0)
	defaults, err := reconcile.InstanceImageDefaults(ctx, p.runtime.client, live, desired.Spec.Incus, launchIdentity)
	if err != nil {
		return deploymentstatus.Diff{State: deploymentstatus.Unknown, Reason: "image_defaults_unavailable"}
	}
	if n.bound {
		if n.binding == nil {
			return deploymentstatus.Diff{State: deploymentstatus.Unknown, Reason: "launch_projection_unavailable"}
		}
		var err error
		desired, launchChanged, err = reconcile.StatusLaunchInstance(desired, live, p.runtime.launch, entry, len(n.binding.Files) > 0, defaults, n.binding.MountRoots...)
		if err != nil {
			return deploymentstatus.Diff{State: deploymentstatus.Unknown, Reason: "launch_projection_unavailable"}
		}
	}
	planned, stop, err := reconcile.PlanInstanceConfiguration(*live, target.instance.Spec, desired.Spec.Incus,
		entry.Applied.OwnedFields, n.liveFileDevices(), p.runtime.allowPower, launchChanged, defaults.Local)
	if err != nil {
		return managedDiffError(err)
	}
	var fields []string
	if planned.Changed || !slices.Equal(planned.Fields, entry.Applied.OwnedFields) {
		fields = changedInstanceFields(*live, planned.Payload)
		if len(fields) == 0 {
			fields = append(fields, "ownership")
		}
	}
	if power := n.instance.Spec.PowerState; power != "Unmanaged" && power != live.StatusCode.String() {
		fields = append(fields, "power")
	}
	if stop {
		return deploymentstatus.Diff{State: "Drifted", Reason: "authorized_configuration_stop", Fields: fields}
	}
	if len(fields) != 0 {
		return deploymentstatus.Diff{State: "Drifted", Reason: "managed_fields_differ", Fields: fields}
	}
	return deploymentstatus.Diff{State: "InSync", Reason: "managed_fields_match"}
}

func (p *statusPublisher) volumeDiff(ctx context.Context, n node, entry journal.Entry, observed *deploymentstatus.Observed) deploymentstatus.Diff {
	var native orphanInventory = p.runtime.client
	if n.key.Member != "" {
		if p.queue == nil || !p.queue.clustered() {
			return deploymentstatus.Diff{State: deploymentstatus.Unknown, Reason: "native_volume_unavailable"}
		}
		writer, err := p.queue.writerOn(ctx, n.key.Member)
		if err != nil {
			return deploymentstatus.Diff{State: deploymentstatus.Unknown, Reason: "native_volume_unavailable"}
		}
		native = writer
	}
	live, etag, err := native.GetCustomVolume(ctx, n.key.Pool, n.key.Name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return deploymentstatus.Diff{State: "Missing", Reason: "native_volume_missing"}
	}
	if err != nil || live == nil || !incusapi.ExactETag(etag) || live.Name != n.key.Name {
		return deploymentstatus.Diff{State: deploymentstatus.Unknown, Reason: "native_volume_unavailable"}
	}
	if observed.State == "Present" {
		digest, err := observer.VolumeDigest(*live)
		if err != nil || observed.Digest != hex.EncodeToString(digest[:]) {
			*observed = deploymentstatus.Observed{State: "Stale"}
		}
	}
	if !markerMatches(live.Config, entry) ||
		(entry.Applied.VolumeCreatedAt != "" && entry.Applied.VolumeCreatedAt != live.CreatedAt.UTC().Format(time.RFC3339Nano)) {
		return deploymentstatus.Diff{State: "Blocked", Reason: "ownership_conflict"}
	}
	planned, err := reconcile.PlanVolume(live, n.key.Name, n.volume.Spec.Incus, entry.Applied.OwnedFields)
	if err != nil {
		return managedDiffError(err)
	}
	var fields []string
	if planned.Changed || !slices.Equal(planned.Fields, entry.Applied.OwnedFields) {
		if live.Description != planned.Update.Description {
			fields = append(fields, "description")
		}
		if !maps.Equal(live.Config, planned.Update.Config) {
			fields = append(fields, "config")
		}
		if len(fields) == 0 {
			fields = append(fields, "ownership")
		}
		return deploymentstatus.Diff{State: "Drifted", Reason: "managed_fields_differ", Fields: fields}
	}
	return deploymentstatus.Diff{State: "InSync", Reason: "managed_fields_match"}
}

func markerMatches(config api.ConfigMap, entry journal.Entry) bool {
	marker, err := journal.ReadMarker(config)
	return err == nil && entry.Applied != nil && !entry.Applied.Retained && marker == entry.Applied.Marker &&
		(entry.Applied.NativeUUID == "" || config["volatile.uuid"] == entry.Applied.NativeUUID)
}

func managedDiffError(err error) deploymentstatus.Diff {
	var conflict *ownership.ConflictError
	switch {
	case errors.As(err, &conflict):
		return deploymentstatus.Diff{State: "Blocked", Reason: "unowned_field_conflict"}
	case errors.Is(err, reconcile.ErrNetworkChange), errors.Is(err, reconcile.ErrFileUpdatePending), errors.Is(err, reconcile.ErrLiveFileUpdate):
		return deploymentstatus.Diff{State: "Blocked", Reason: statusReason(err), Fields: []string{"devices"}}
	case errors.Is(err, reconcile.ErrUnsupported), errors.Is(err, ownership.ErrImmutableChange):
		return deploymentstatus.Diff{State: "Blocked", Reason: "lifecycle_change_required"}
	default:
		return deploymentstatus.Diff{State: deploymentstatus.Unknown, Reason: "managed_fields_unverified"}
	}
}

func changedInstanceFields(live api.Instance, planned api.InstancePut) []string {
	var fields []string
	if !maps.Equal(live.Config, planned.Config) {
		fields = append(fields, "config")
	}
	if !maps.EqualFunc(live.Devices, planned.Devices, maps.Equal) {
		fields = append(fields, "devices")
	}
	if !slices.Equal(live.Profiles, planned.Profiles) {
		fields = append(fields, "profiles")
	}
	if live.Description != planned.Description {
		fields = append(fields, "description")
	}
	return fields
}

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/management"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/ocipull"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const maxStatusResources = 2048

type statusPublisher struct {
	runtime *Runtime
	queue   *workQueue
	binding journal.Binding
	// serverID identifies the pinned server key for readback clients that
	// verify the status against their own pin.
	serverID uuid.UUID
	project  string
	epoch    uuid.UUID
	image    manifest.OCIImageSource
	arch     string
	mapping  ocipull.PublicIdentity
	// latest is the last sampled document, served by the control API.
	latest atomic.Pointer[deploymentstatus.Deployment]
	logger *zap.Logger
}

// Latest returns the last sampled status document.
func (p *statusPublisher) Latest() (deploymentstatus.Deployment, bool) {
	current := p.latest.Load()
	if current == nil {
		return deploymentstatus.Deployment{}, false
	}
	return *current, true
}

func (p *statusPublisher) run(ctx context.Context) {
	// The control API serves the sampled document even when the legacy
	// status file cannot be written.
	root, err := openStatusDirectory(p.runtime.management.Dir())
	if err == nil {
		defer func() { _ = root.Close() }()
	}
	ticker := time.NewTicker(statusPublishInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		query, cancel := context.WithTimeout(ctx, statusSampleTimeout)
		started := time.Now()
		status := p.sample(query)
		if query.Err() != nil && ctx.Err() == nil && p.logger != nil {
			// Reads cut off by the deadline surface as journal, broker and
			// native conditions that are not verified.
			p.logger.Warn("status sample exceeded its deadline", zap.Duration("took", time.Since(started)))
		} else if p.logger != nil {
			p.logger.Debug("status sampled", zap.Duration("took", time.Since(started)),
				zap.String("journal", status.Journal.Reason), zap.String("applied", status.AppliedRevision))
		}
		cancel()
		raw, err := json.Marshal(status)
		if err == nil && len(raw) > deploymentstatus.MaxBytes {
			status.Resources = []deploymentstatus.Resource{}
			status.AppliedRevision = ""
			status.Observation = condition(deploymentstatus.Unknown, "resource_projection_too_large")
			status.Conditions = []deploymentstatus.Condition{status.Observation}
			raw, err = json.Marshal(status)
		}
		p.latest.Store(&status)
		if err == nil && root != nil {
			_ = policy.WriteFile(root, deploymentstatus.Filename, raw, 0644)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func openStatusDirectory(path string) (*os.Root, error) {
	parent, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	if err := parent.Mkdir(deploymentstatus.Directory, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := parent.Lstat(deploymentstatus.Directory)
	if err != nil || !info.IsDir() {
		return nil, errors.New("status directory is unavailable")
	}
	root, err := parent.OpenRoot(deploymentstatus.Directory)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, errors.New("status directory changed while opening")
	}
	return root, nil
}

func condition(state, reason string) deploymentstatus.Condition {
	return deploymentstatus.Condition{State: state, Reason: reason}
}

// statusSampleAttempts bounds how often a sample is taken again when the
// journal or the source changed while it was read. In cluster mode the member
// broker controller writes the journal continuously.
const statusSampleAttempts = 3

// statusSampleTimeout bounds one sample with its retries. A cluster sample
// reads every member's inventory.
const statusSampleTimeout = 30 * time.Second

// statusPublishInterval is the pause between two samples.
const statusPublishInterval = 5 * time.Second

// sourceValidUntil is how long a verified source stays verified in the
// published status. Beyond the source's own two intervals it covers the
// longest sample and the pause before the next one, so a reader never sees a
// verified source expire only because the document is being refreshed.
func sourceValidUntil(verifiedAt time.Time, interval time.Duration) time.Time {
	return verifiedAt.Add(2*interval + statusSampleTimeout + statusPublishInterval)
}

func (p *statusPublisher) sample(ctx context.Context) deploymentstatus.Deployment {
	var d deploymentstatus.Deployment
	for attempt := 1; ; attempt++ {
		d = p.sampleOnce(ctx)
		if attempt == statusSampleAttempts || !changedDuringRead(d) || ctx.Err() != nil {
			return d
		}
		if p.logger != nil {
			p.logger.Debug("status sample changed during read; sampling again",
				zap.Int("attempt", attempt), zap.String("journal", d.Journal.Reason), zap.String("source", d.Source.Reason))
		}
	}
}

func changedDuringRead(d deploymentstatus.Deployment) bool {
	return d.Journal.Reason == "journal_changed_during_read" || d.Source.Reason == "source_changed_during_read"
}

func (p *statusPublisher) sampleOnce(ctx context.Context) deploymentstatus.Deployment {
	d := deploymentstatus.Deployment{
		SchemaVersion: deploymentstatus.SchemaVersion,
		ServerID:      p.serverID,
		ControllerID:  p.binding.Controller,
		Project:       p.project,
		Source:        deploymentstatus.Source{Condition: condition(deploymentstatus.Unknown, "source_unverified")},
		Observation:   condition(deploymentstatus.Unknown, "observation_incomplete"),
		Journal:       condition(deploymentstatus.Unknown, "journal_unavailable"),
		Handoff:       condition(deploymentstatus.Unknown, "handoff_unverified"),
		Release:       deploymentstatus.Release{Condition: condition(deploymentstatus.Unknown, "release_unverified"), Roles: []deploymentstatus.Role{}},
		Broker:        deploymentstatus.Broker{Condition: condition(deploymentstatus.Unknown, "broker_ack_unverified")},
		Resources:     []deploymentstatus.Resource{},
	}
	p.collect(ctx, &d)
	d.PublishedAt = time.Now().UTC()
	d.Conditions = []deploymentstatus.Condition{d.Source.Condition, d.Observation, d.Journal, d.Handoff, d.Release.Condition, d.Broker.Condition}
	if d.Broker.Material != (deploymentstatus.Condition{}) {
		d.Conditions = append(d.Conditions, d.Broker.Material)
	}
	for _, member := range d.MemberBrokers {
		d.Conditions = append(d.Conditions, member.Condition)
	}
	if d.ActiveRevision != "" && d.Release.PinnedDigest != "" {
		d.Conditions = append(d.Conditions, d.Evaluate(d.PublishedAt, d.ActiveRevision, d.Release.PinnedDigest))
	}
	return d
}

func (p *statusPublisher) collect(ctx context.Context, d *deploymentstatus.Deployment) {
	r := p.runtime
	active, err := readSource(ctx, r.st)
	if err != nil {
		return
	}
	d.ActiveRevision = active.Revision.Commit
	d.Source.CandidateRevision = active.Candidate
	d.Source.VerifiedAt = active.VerifiedAt
	if !active.VerifiedAt.IsZero() {
		d.Source.ValidUntil = sourceValidUntil(active.VerifiedAt, r.source.interval)
	}
	switch {
	case active.Fresh && sourceReason(active.graph) == "" && d.Source.ValidUntil.After(time.Now()) && active.Candidate == active.Revision.Commit:
		d.Source.Condition = condition(deploymentstatus.Verified, "source_verified")
	case active.Reason != "":
		d.Source.Condition = condition(deploymentstatus.Unknown, active.Reason)
		d.Source.Detail = active.Detail
	}
	journalView, err := r.store.Readback(ctx)
	if err != nil || journalView.Revision != active.Revision || active.graph == nil {
		return
	}
	set, err := manifest.DecodeSnapshot(journalView.Snapshot)
	if err != nil {
		return
	}
	byKey := make(map[manifest.Identity]journal.Entry, len(journalView.Entries))
	for _, entry := range journalView.Entries {
		byKey[entry.Key] = entry
	}
	if p.coverageComplete(ctx, active.graph) {
		d.Observation = condition(deploymentstatus.Verified, "observation_complete")
	}
	if r.management.HandoffSettled() && management.HandoffWorkerAbsent(ctx, r.client) {
		d.Handoff = condition(deploymentstatus.Verified, "handoff_settled")
	}
	d.Release = p.release(ctx, set)
	p.broker(ctx, active, d)
	fences := p.memberBrokers(ctx, d)
	if d.Broker.State == deploymentstatus.Verified {
		primary := ""
		if r.broker != nil && active.graph.clustered() {
			primary = r.broker.Scope().Member.String()
		}
		fences[primary] = certificateFence{
			session:  d.Broker.Session,
			revision: policy.Revision{Epoch: d.Broker.PolicyEpoch, Generation: d.Broker.PolicyGeneration, Hash: d.Broker.PolicyHash},
		}
	}
	resources, absent := p.resources(ctx, active, set, byKey, fences, journalView.InheritedCertificates, p.certificateReader())
	d.Resources = resources
	pending := journalView.Pending
	for _, entry := range absent {
		if entry.Pending != nil {
			pending--
		}
	}
	maintenance := deploymentstatus.VolumeMaintenance{
		Condition: condition(deploymentstatus.Unknown, "collection_unobserved"),
	}
	if item, err := r.st.Get(ctx, metadata(statusType, fileProjectionGC)); err == nil {
		last := item.(*statusResource).TypedSpec().Collection
		if last.Revision == active.Revision && active.Fresh {
			maintenance = last.VolumeMaintenance
			maintenance.State = deploymentstatus.Pending
			if maintenance.Reason == "collection_complete" {
				maintenance.State = deploymentstatus.Verified
			}
		}
	}
	maintenance.PendingRecovery = journalView.Pending
	for _, entry := range journalView.Entries {
		maintenance.RetiredIntents += len(entry.RetiredIntents)
	}
	d.VolumeMaintenance = &maintenance
	d.PendingOps = &pending
	d.Journal = condition(deploymentstatus.Verified, "journal_available")
	if pending != 0 {
		d.Journal.Reason = "journal_operations_pending"
	}
	if current, err := r.store.Readback(ctx); err != nil || current.Revision != active.Revision || current.Pending != journalView.Pending ||
		!absentEntriesUnchanged(current.Entries, absent) {
		d.Journal = condition(deploymentstatus.Unknown, "journal_changed_during_read")
	}
	// Preserve stable non-fresh source reasons (e.g. management_upgrade_blocked).
	// Only overwrite when the source resource moved during this sample.
	if current, err := readSource(ctx, r.st); err != nil ||
		current.Revision != active.Revision ||
		current.Fresh != active.Fresh ||
		current.Reason != active.Reason ||
		current.Detail != active.Detail ||
		current.Candidate != active.Candidate {
		d.Source.Condition = condition(deploymentstatus.Unknown, "source_changed_during_read")
		d.Source.Detail = ""
	}
	if d.Resources != nil && p.resourcesApplied(d.Resources) {
		d.AppliedRevision = active.Revision.Commit
	}
	if d.Resources == nil {
		d.Resources = []deploymentstatus.Resource{}
		d.Observation = condition(deploymentstatus.Unknown, "resource_projection_too_large")
	}
}

func absentEntriesUnchanged(entries []journal.Entry, absent map[manifest.Identity]journal.Entry) bool {
	if len(absent) == 0 {
		return true
	}
	matched := 0
	for _, entry := range entries {
		if before, exists := absent[entry.Key]; exists {
			if !reflect.DeepEqual(before, entry) {
				return false
			}
			matched++
		}
	}
	return matched == len(absent)
}

func (p *statusPublisher) coverageComplete(ctx context.Context, g *graph) bool {
	scopes := make(map[observer.Scope]bool)
	for _, scope := range g.instanceScopes(p.project) {
		scopes[scope] = true
	}
	for _, n := range g.nodes {
		scopes[n.observation().Scope] = true
		for _, required := range n.requires {
			scopes[required.Scope] = true
		}
	}
	for scope := range scopes {
		if !p.covered(ctx, scope) {
			return false
		}
	}
	return true
}

func (p *statusPublisher) covered(ctx context.Context, scope observer.Scope) bool {
	item, err := p.runtime.st.Get(ctx, scope.CoveragePointer())
	if err != nil {
		return false
	}
	return readbackCovered(*item.(*observer.Coverage).TypedSpec(), time.Now())
}

// readbackCovered reports whether the observation of a scope is complete
// enough for readback. IncusObserver resyncs every five minutes by default;
// allow one missed interval and require its live connection. A periodic
// resync withdraws completeness while it rereads the inventory, but the last
// complete inventory stays the readback until the resync ends.
func readbackCovered(c observer.CoverageSpec, now time.Time) bool {
	fresh := !c.LastSuccess.IsZero() && !c.LastSuccess.After(now) && now.Sub(c.LastSuccess) <= 10*time.Minute
	return c.Connected && fresh && (c.Complete || c.Reason == "resyncing")
}

func (p *statusPublisher) release(ctx context.Context, set manifest.Set) deploymentstatus.Release {
	result := deploymentstatus.Release{
		Condition:          condition(deploymentstatus.Unknown, "release_unverified"),
		ManagementIdentity: p.runtime.source.managementIdentity,
		Roles:              []deploymentstatus.Role{},
	}
	if set.IncusOps == nil {
		return result
	}
	layout := set.IncusOps.Spec
	for _, role := range []struct{ label, name string }{{"reconciler", layout.ReconcilerRef.Name}, {"broker", layout.BrokerRef.Name}} {
		result.Roles = append(result.Roles, management.ObserveRole(ctx, p.runtime.client, role.label, role.name,
			p.project, p.binding.Controller, result.ManagementIdentity))
	}
	var image manifest.ImageSpec
	for _, instance := range set.Instances {
		if instance.Metadata.Name == layout.ReconcilerRef.Name && instance.Metadata.Project == p.project {
			image, _ = instance.Spec.ImportImage()
			break
		}
	}
	if image.Source.OCI == nil {
		return result
	}
	source := *image.Source.OCI
	result.PinnedDigest = source.Digest
	if p.image != source || p.arch != image.Architecture {
		mapping, err := ocipull.ResolvePublicIdentity(ctx, source, image.Architecture)
		if err != nil {
			result.Reason = "release_manifest_unverified"
			return result
		}
		p.image, p.arch, p.mapping = source, image.Architecture, mapping
	}
	if !deploymentstatus.ValidVersion(p.mapping.Version) || !deploymentstatus.ValidCommit(p.mapping.SourceRevision) {
		result.Reason = "release_labels_unavailable"
		return result
	}
	result.Version, result.SourceRevision = p.mapping.Version, p.mapping.SourceRevision
	for i, role := range result.Roles {
		if role.Fingerprint != p.mapping.Fingerprint || role.Architecture != image.Architecture {
			result.Reason = "role_fingerprint_unverified"
			return result
		}
		result.Roles[i].PlatformDigest = p.mapping.PlatformDigest
	}
	if !p.runtime.client.ImageReleaseLabels(ctx, p.mapping.Fingerprint, image.Architecture, result.Version, result.SourceRevision) {
		result.Reason = "native_release_labels_unverified"
		return result
	}
	result.Condition = condition(deploymentstatus.Verified, "release_identity_verified")
	return result
}

func (p *statusPublisher) broker(ctx context.Context, active sourceSpec, d *deploymentstatus.Deployment) {
	r := p.runtime
	if r.broker == nil {
		return
	}
	item, err := r.st.Get(ctx, metadata(brokerPolicyType, brokerPolicyID))
	if err != nil {
		return
	}
	state := item.(*policyResource).TypedSpec()
	if state.Source != active.Revision || state.Reason != "policy_acknowledged" {
		return
	}
	d.Broker.Material = materialCondition(state.MaterialReason)
	publication, err := r.store.PreparedPolicy(ctx, p.epoch)
	if err != nil || publication.Source != active.Revision || publication.Revision != state.Revision {
		return
	}
	d.Broker.PolicyEpoch, d.Broker.PolicyGeneration, d.Broker.PolicyHash = state.Revision.Epoch, state.Revision.Generation, state.Revision.Hash
	observed, err := r.broker.GetStatus(ctx)
	if err != nil {
		return
	}
	ack, session, err := brokercontrol.Current(observed, p.epoch, time.Now(), deploymentstatus.MaxAckAge)
	if err != nil || ack.Revision != publication.Revision {
		return
	}
	bundle, err := policy.DecodeBundle(publication.Data)
	if err != nil || len(bundle.Bundle.Bindings) != len(ack.Ready) {
		return
	}
	for _, binding := range bundle.Bundle.Bindings {
		if !slices.Contains(ack.Ready, binding.ID) {
			return
		}
	}
	d.Broker.Session, d.Broker.ObservedAt = session, ack.RefreshedAt
	d.Broker.Condition = condition(deploymentstatus.Verified, "broker_ack_current")
}

// memberBrokers reports the broker of every enrolled member other than the
// original one. A member without a status of its own round is unreported.
func (p *statusPublisher) memberBrokers(ctx context.Context, d *deploymentstatus.Deployment) map[string]certificateFence {
	fences := make(map[string]certificateFence)
	brokers := p.runtime.brokers
	if brokers == nil {
		return fences
	}
	for _, id := range brokers.ids() {
		member := deploymentstatus.MemberBroker{Member: brokers.byID[id].member.Name,
			Condition: condition(deploymentstatus.Pending, "member_broker_unreported")}
		if item, err := p.runtime.st.Get(ctx, metadata(memberBrokerType, id)); err == nil {
			status := item.(*memberBrokerResource).TypedSpec()
			member = memberBrokerCondition(member.Member, *status, time.Now())
			if session, err := uuid.Parse(status.Session); err == nil && member.State == deploymentstatus.Verified {
				fences[id] = certificateFence{session: session, revision: status.Revision}
			}
		}
		d.MemberBrokers = append(d.MemberBrokers, member)
	}
	return fences
}

// memberBrokerCondition is Verified only for a recent round that found the
// broker ready on the pinned release; a broker that stopped answering keeps
// no earlier readiness.
func memberBrokerCondition(name string, status memberBrokerStatus, now time.Time) deploymentstatus.MemberBroker {
	member := deploymentstatus.MemberBroker{Member: name, Release: status.Release, ReleaseHeld: status.ReleaseHeld,
		PolicyGeneration: status.Revision.Generation, Condition: condition(deploymentstatus.Pending, status.Reason)}
	if status.Reason == "" {
		member.Reason = "member_broker_unreported"
	}
	stale := status.ObservedAt.IsZero() || now.Sub(status.ObservedAt) > brokerAckMaxAge
	if stale && status.Reason != "" {
		member.Reason = "member_broker_status_stale"
	}
	if !stale {
		member.AckFailure = status.AckFailure
		member.ClockAheadMS = status.ClockAheadMS
	}
	if status.Ready && status.Reason == memberBrokerReady && !status.ReleaseHeld && !stale {
		member.Condition = condition(deploymentstatus.Verified, memberBrokerReady)
	}
	return member
}

func (p *statusPublisher) resourcesApplied(resources []deploymentstatus.Resource) bool {
	for _, resource := range resources {
		if resource.Reconciliation.State != deploymentstatus.Verified {
			return false
		}
	}
	return len(resources) > 0
}

// materialCondition reports material delivery for the acknowledged policy. An
// outage or a refused push is pending and recovers on its own; a denied or
// missing source does not.
func materialCondition(reason string) deploymentstatus.Condition {
	switch reason {
	case materialDelivered:
		return condition(deploymentstatus.Verified, reason)
	case materialDenied:
		return condition(deploymentstatus.Unhealthy, reason)
	case materialUnavailable, materialPushBlocked:
		return condition(deploymentstatus.Pending, reason)
	default:
		return condition(deploymentstatus.Unknown, "material_unreported")
	}
}

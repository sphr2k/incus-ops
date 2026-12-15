package engine

import (
	"context"
	"errors"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/owned"
	"github.com/lxc/incus/v7/shared/api"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
	"github.com/sphr2k/incus-ops/internal/redact"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

const sourceType = "ActiveSnapshots.incus-ops.io"
const sourceID = "active"

var errSnapshotScope = errors.New("manifest snapshot exceeds the configured project or pool scope")

type snapshotSource interface {
	Poll(ctx context.Context) (gitsource.Result, error)
	PollFromAccepted(ctx context.Context, acceptedCommit string) (gitsource.Result, error)
}

type sourceModifier interface {
	Modify(ctx context.Context, r resource.Resource, fn func(resource.Resource) error, opts ...owned.ModifyOption) error
}

type sourceSpec struct {
	Revision   journal.Revision
	Candidate  string
	Fresh      bool
	VerifiedAt time.Time
	Reason     string
	// Detail is the redacted cause of a blocked management handoff or a
	// rejected Git candidate (source_unverified).
	Detail string
	graph  *graph
	// cached permits declared-resource reconciliation after a fetch failure.
	cached bool
	// handoffHeld marks a poll that a pending or staged management handoff
	// holds. The source reason may name the Git check, but the cached graph
	// stays unusable while the handoff holds it (#644).
	handoffHeld bool
}

func sourceReason(g *graph) string {
	if g != nil && g.inclusion.Unknown {
		return "source_identity_unknown"
	}
	if g != nil && g.inclusion.Partial() {
		return "source_declarations_invalid"
	}
	return ""
}

func (s sourceSpec) usable() bool {
	return s.graph != nil && (s.Fresh || s.cached && s.Reason == "source_unverified" && !s.handoffHeld)
}

func (s sourceSpec) mayRetire(key manifest.Identity) bool {
	return s.Fresh && s.graph != nil && !s.graph.inclusion.Unknown && !s.graph.inclusion.Protects(key)
}

type sourceExtension struct{}

func (sourceExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: sourceType, DefaultNamespace: observer.Namespace}
}

// Graphs are immutable after compilation and remain private to the engine.
func (s sourceSpec) DeepCopy() sourceSpec { return s }

type sourceResource = typed.Resource[sourceSpec, sourceExtension]

func metadata(kind resource.Type, id resource.ID) resource.Metadata {
	return resource.NewMetadata(observer.Namespace, kind, id, resource.VersionUndefined)
}

type ingressNetworkReader interface {
	GetNetwork(context.Context, string) (*api.Network, string, error)
}

type sourceController struct {
	ingressNetworks    ingressNetworkReader
	git                snapshotSource
	store              *journal.Journal
	project            string
	pools              []string
	interval           time.Duration
	metrics            *telemetry.Reconcile
	launch             reconcile.LaunchConfig
	managementIdentity string
	handoff            managementHandoff
	// stagedPoll limits Git polls while a staged plan waits for its helper.
	stagedPoll   time.Time
	cacheEnabled bool
	trigger      *sourceTrigger
	// members is the exact enrollment in cluster mode and empty otherwise.
	members []manifest.MemberEnrollment
}

func (s *sourceController) Name() string               { return "GitSnapshotController" }
func (s *sourceController) Inputs() []controller.Input { return nil }

func (s *sourceController) Outputs() []controller.Output {
	return []controller.Output{{Type: sourceType, Kind: controller.OutputExclusive}}
}

func (s *sourceController) Run(ctx context.Context, r controller.Runtime, logger *zap.Logger) error {
	last, err := s.restore(ctx)
	if err != nil {
		return err
	}
	var verifiedCommit string
	s.metrics.Source(false, time.Time{})
	// Revoke any in-memory source authority left over from a controller restart.
	if err := publishSource(ctx, r, last); err != nil {
		return err
	}
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	var wake chan struct{}
	if s.trigger != nil {
		wake = s.trigger.wake
	}
	for {
		if s.trigger != nil {
			s.trigger.begin()
		}
		last = s.poll(ctx, r, logger, last, verifiedCommit)
		if ctx.Err() != nil {
			return nil
		}
		if last.Fresh {
			verifiedCommit = last.Revision.Commit
			last.VerifiedAt = time.Now().UTC()
		}
		if err := publishSource(ctx, r, last); err != nil {
			return err
		}
		s.metrics.Source(last.Fresh, time.Now())
		if s.trigger != nil {
			s.trigger.finish(last)
		}
		r.ResetRestartBackoff()
		var handoff <-chan time.Time
		if last.Reason == "management_upgrade_pending" {
			handoff = time.After(2 * time.Second)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-handoff:
		case <-wake:
		}
	}
}

func (s *sourceController) poll(ctx context.Context, r sourceModifier, logger *zap.Logger, last sourceSpec, verifiedCommit string) sourceSpec {
	var staged string
	previous := last.Detail
	last.Detail = ""
	last.handoffHeld = false
	if s.handoff != nil {
		state, err := s.handoff.Maintain(ctx)
		if err != nil || state.Pending {
			last.handoffHeld = true
			last.Fresh, last.Reason = false, "management_upgrade_pending"
			if err != nil {
				last.Reason = "management_upgrade_blocked"
				last.Detail = redact.Detail(err)
				logBlocked(logger, "management handoff maintain blocked", last.Detail, previous)
			}
			// A staged plan is not binding. Keep watching Git for a newer
			// revision at the normal interval (#453).
			if time.Since(s.stagedPoll) < s.interval {
				return last
			}
			if err != nil || state.Staged == "" {
				if s.cacheEnabled {
					result, gitErr := s.git.PollFromAccepted(ctx, last.Revision.Commit)
					last.Candidate = result.FetchedRevision
					s.stagedPoll = time.Now()
					if gitErr != nil || !result.Fresh {
						return rejectGit(last, gitErr, previous, logger)
					}
				}
				return last
			}
			staged, s.stagedPoll = state.Staged, time.Now()
		}
	}
	result, err := s.git.PollFromAccepted(ctx, last.Revision.Commit)
	last.Candidate = result.FetchedRevision
	if staged != "" {
		if err != nil || !result.Fresh {
			return rejectGit(last, err, previous, logger)
		}
		if result.Snapshot.Revision == staged {
			return last
		}
		// An invalid revision must not cancel a valid staged plan.
		set, err := result.Snapshot.Manifests()
		if err != nil {
			return last
		}
		g, err := s.compileGraph(set)
		if err != nil || set.Inclusion.Partial() || s.verifyIngressNetworks(ctx, g) != nil {
			return last
		}
		// Retire the staged plan and its helper before the newer revision
		// can activate or stage its own plan.
		if err := s.handoff.Supersede(ctx, result.Snapshot.Revision); err != nil {
			if logger != nil {
				logger.Warn("management handoff supersede blocked", zap.Error(err),
					zap.String("staged", staged), zap.String("candidate", result.Snapshot.Revision))
			}
			return last
		}
		last.Fresh, last.Reason = false, ""
	}
	switch {
	case err != nil || !result.Fresh:
		if last.cached && !result.CheckedAt.IsZero() && result.Snapshot.IsRuntimeSnapshot() &&
			result.Snapshot.DescendsFrom(last.Revision.Commit) && result.Snapshot.Revision != last.Revision.Commit {
			last, _ = s.admit(ctx, last, result.Snapshot, false)
		}
		last = rejectGit(last, err, previous, logger)
	case verifiedCommit == result.Snapshot.Revision && last.Revision.Commit == verifiedCommit:
		last.Fresh, last.Reason = true, sourceReason(last.graph)
	default:
		var candidate *handoffCandidate
		last, candidate = s.accept(ctx, last, result.Snapshot)
		if last.Fresh && logger != nil {
			for requirement := range last.graph.ingressNetworkRequirements() {
				if requirement.DNSDomain != "" {
					logger.Warn("Ingress backend uses instance DNS", zap.String("network", requirement.Name),
						zap.String("domain", requirement.DNSDomain))
				}
			}
		}
		if candidate != nil && s.handoff != nil {
			if err := publishSource(ctx, r, last); err != nil {
				return last
			}
			last.Reason = "management_upgrade_pending"
			if err := s.handoff.Schedule(ctx, *candidate); err != nil {
				last.Reason = "management_upgrade_blocked"
				last.Detail = redact.Detail(err)
				logBlocked(logger, "management handoff schedule blocked", last.Detail, previous,
					zap.String("candidate", candidate.Commit))
			}
		}
	}
	return last
}

// rejectGit reports a Git check that failed or is not fresh. The check names
// the source reason, even while a handoff plan is staged, pending or blocked
// (#644). A check that failed without an error has no cause to publish.
func rejectGit(last sourceSpec, err error, previous string, logger *zap.Logger) sourceSpec {
	last.Fresh, last.Reason, last.Detail = false, "source_unverified", ""
	if err != nil {
		last.Detail = redact.Detail(err)
		logBlocked(logger, "git source rejected", last.Detail, previous,
			zap.String("candidate", last.Candidate))
	}
	return last
}

// logBlocked reports a blocked handoff as a warning when its cause changes
// and at debug level while it persists, so each poll does not repeat it.
func logBlocked(logger *zap.Logger, message, detail, previous string, fields ...zap.Field) {
	if logger == nil {
		return
	}
	fields = append(fields, zap.String("detail", detail))
	if detail != previous {
		logger.Warn(message, fields...)
		return
	}
	logger.Debug(message, fields...)
}

func (s *sourceController) restore(ctx context.Context) (sourceSpec, error) {
	revision, data, err := s.store.ActiveSnapshot(ctx)
	if err != nil {
		return sourceSpec{}, err
	}
	active := sourceSpec{Revision: revision, Reason: "waiting_for_source", cached: s.cacheEnabled}
	if len(data) == 0 {
		return active, nil
	}
	set, err := s.store.DecodeSnapshot(data)
	if err != nil {
		return sourceSpec{}, journal.ErrWrongJournal
	}
	active.graph, err = s.compile(set)
	if err != nil {
		active.Reason = "stored_snapshot_out_of_scope"
	}
	return active, nil
}

func (s *sourceController) accept(ctx context.Context, active sourceSpec, candidate gitsource.Snapshot) (sourceSpec, *handoffCandidate) {
	return s.admit(ctx, active, candidate, true)
}

func (s *sourceController) admit(ctx context.Context, active sourceSpec, candidate gitsource.Snapshot, fresh bool) (sourceSpec, *handoffCandidate) {
	active.Fresh, active.Reason = false, "candidate_invalid"
	set, err := candidate.Manifests()
	if err != nil {
		return active, nil
	}
	g, err := s.compileGraph(set)
	if err != nil {
		return active, nil
	}
	if !candidate.IsRuntimeSnapshot() {
		if err := s.verifyIngressNetworks(ctx, g); err != nil {
			active.Reason, active.Detail = "ingress_network_unverified", redact.Detail(err)
			return active, nil
		}
	}
	// A standalone runtime admits a cluster declaration only as the
	// management handoff that switches it to cluster mode; it never
	// activates a cluster snapshot itself.
	// A removal of members is a handoff too: the successor drops them.
	switching := s.members == nil && set.Cluster() != nil
	removing := s.members != nil && set.Cluster() != nil && !set.Cluster().MatchesEnrollments(s.members)
	if (switching || removing) && (s.managementIdentity == "" || s.handoff == nil) {
		active.Reason = "cluster_switch_requires_management_handoff"
		return active, nil
	}
	if s.managementIdentity != "" {
		// The active identity may use the previous scheme until the next
		// management handoff.
		if _, same := set.MatchManagementIdentity(s.managementIdentity); !same {
			if _, err := set.ManagementIdentity(); err != nil {
				return active, nil
			}
			if fresh && !set.Inclusion.Partial() && s.handoff != nil {
				if candidate.IsRuntimeSnapshot() {
					if err := s.verifyIngressNetworks(ctx, g); err != nil {
						active.Reason, active.Detail = "ingress_network_unverified", redact.Detail(err)
						return active, nil
					}
				}
				active.Reason = "management_upgrade_candidate"
				return active, &handoffCandidate{
					Active:         active.Revision,
					ActiveValid:    active.graph != nil,
					Commit:         candidate.Revision,
					Desired:        set,
					BindingTargets: g.bindingTargets(),
				}
			}
			return active, nil
		}
		g.handedOff = true
	}
	if switching || removing {
		active.Reason = "cluster_switch_requires_management_handoff"
		return active, nil
	}
	activate := s.store.ActivateDesiredSnapshot
	if candidate.IsRuntimeSnapshot() {
		activate = s.store.ActivateIncludedSnapshot
	}
	revision, err := activate(ctx, active.Revision, candidate.Revision, set, g.bindingTargets())
	if err != nil {
		// The journal checks member moves under its activation lock.
		active.Reason = "candidate_rejected"
		if errors.Is(err, journal.ErrPlacementTransition) {
			active.Reason = "placement_change_rejected"
		}
		return active, nil
	}
	active.Revision, active.graph = revision, g
	active.Fresh, active.Reason = fresh, sourceReason(g)
	active.cached = active.cached || candidate.IsRuntimeSnapshot()
	return active, nil
}

func (s *sourceController) activateSuccessor(ctx context.Context, previousCommit, commit string, set manifest.Set) error {
	g, err := s.compile(set)
	if err != nil {
		return err
	}
	if err := s.verifyIngressNetworks(ctx, g); err != nil {
		return err
	}
	rev, _, err := s.store.ActiveSnapshot(ctx)
	if err != nil {
		return err
	}
	if rev.Commit != previousCommit && rev.Commit != commit {
		return errManagementUnavailable
	}
	_, err = s.store.ActivateDesiredSnapshot(ctx, rev, commit, set, g.bindingTargets())
	return err
}

// compileGraph compiles under the runtime's enrollment. A cluster
// declaration must name exactly that enrollment. A standalone runtime
// compiles a declaration under its declared members, so that the handoff
// which switches it to cluster mode is checked against the graph the
// successor compiles; members whose enrollment the handoff resolves compile
// under a placeholder.
func (s *sourceController) compileGraph(set manifest.Set) (*graph, error) {
	members := s.members
	if cluster := set.Cluster(); cluster != nil {
		switch {
		case members == nil:
			members = cluster.CompileEnrollments()
		case !cluster.MatchesEnrollments(members):
			// A candidate that only removes members compiles under the
			// members it keeps, as its successor will.
			kept, ok := removalMembers(members, cluster)
			if !ok {
				return nil, errors.Join(errSnapshotScope, errors.New("IncusOps.spec.cluster differs from the runtime's member enrollment"))
			}
			members = kept
		}
	}
	return compileMemberGraph(set, s.project, s.pools, s.launch, members)
}

// removalMembers returns the runtime members that a declaration removing some
// of them keeps, each with its enrollment. It reports false unless every
// declared member is enrolled under its declared enrollment, the standalone
// member stays and at least one runtime member is dropped.
func removalMembers(members []manifest.MemberEnrollment, cluster *manifest.ClusterSpec) ([]manifest.MemberEnrollment, bool) {
	var kept []manifest.MemberEnrollment
	for _, member := range members {
		declared := cluster.Member(member.Name)
		if declared == nil {
			continue
		}
		if declared.Enrollment != "" && declared.Enrollment != member.ID.String() {
			return nil, false
		}
		kept = append(kept, member)
	}
	if len(kept) != len(cluster.Members) || len(kept) == len(members) || cluster.Member(cluster.StandaloneMember) == nil {
		return nil, false
	}
	return kept, true
}

func (s *sourceController) compile(set manifest.Set) (*graph, error) {
	g, err := s.compileGraph(set)
	if err != nil || s.managementIdentity == "" {
		return g, err
	}
	if _, same := set.MatchManagementIdentity(s.managementIdentity); !same {
		return nil, errManagementUnavailable
	}
	g.handedOff = true
	return g, nil
}

func publishSource(ctx context.Context, r sourceModifier, current sourceSpec) error {
	empty := typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), sourceSpec{})
	return r.Modify(ctx, empty, func(value resource.Resource) error {
		*value.(*sourceResource).TypedSpec() = current
		return nil
	})
}

func readSource(ctx context.Context, st state.State) (sourceSpec, error) {
	item, err := st.Get(ctx, metadata(sourceType, sourceID))
	if err != nil {
		return sourceSpec{}, err
	}
	return *item.(*sourceResource).TypedSpec(), nil
}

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
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/management"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

const sourceType = "ActiveSnapshots.incus-ops.io"
const sourceID = "active"

var errSnapshotScope = errors.New("manifest snapshot exceeds the configured project or pool scope")

type sourceSpec struct {
	Revision   journal.Revision
	Candidate  string
	Fresh      bool
	VerifiedAt time.Time
	Reason     string
	graph      *graph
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

type sourceController struct {
	git                *gitsource.Source
	store              *journal.Journal
	project            string
	pools              []string
	interval           time.Duration
	metrics            *telemetry.Reconcile
	launch             reconcile.LaunchConfig
	managementIdentity string
	upgrade            *management.Coordinator
}

func (s *sourceController) Name() string               { return "GitSnapshotController" }
func (s *sourceController) Inputs() []controller.Input { return nil }

func (s *sourceController) Outputs() []controller.Output {
	return []controller.Output{{Type: sourceType, Kind: controller.OutputExclusive}}
}

func (s *sourceController) Run(ctx context.Context, r controller.Runtime, _ *zap.Logger) error {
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
	for {
		last = s.poll(ctx, r, last, verifiedCommit)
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
		}
	}
}

func (s *sourceController) poll(ctx context.Context, r controller.Runtime, last sourceSpec, verifiedCommit string) sourceSpec {
	if s.upgrade != nil {
		pending, err := s.upgrade.Maintain(ctx)
		if err != nil || pending {
			last.Fresh, last.Reason = false, "management_upgrade_pending"
			if err != nil {
				last.Reason = "management_upgrade_blocked"
			}
			return last
		}
	}
	result, err := s.git.PollFromAccepted(ctx, last.Revision.Commit)
	last.Candidate = result.FetchedRevision
	switch {
	case err != nil || !result.Fresh:
		last.Fresh, last.Reason = false, "source_unverified"
	case verifiedCommit == result.Snapshot.Revision && last.Revision.Commit == verifiedCommit:
		last.Fresh, last.Reason = true, ""
	default:
		last = s.accept(ctx, last, result.Snapshot)
		if last.Reason == "management_upgrade_candidate" && s.upgrade != nil {
			if err := publishSource(ctx, r, last); err != nil {
				return last
			}
			last.Reason = "management_upgrade_pending"
			if err := s.scheduleUpgrade(ctx, last, result.Snapshot); err != nil {
				last.Reason = "management_upgrade_blocked"
			}
		}
	}
	return last
}

func (s *sourceController) scheduleUpgrade(ctx context.Context, active sourceSpec, candidate gitsource.Snapshot) error {
	revision, data, err := s.store.ActiveSnapshot(ctx)
	if err != nil || revision != active.Revision || active.graph == nil {
		return errManagementUnavailable
	}
	before, err := manifest.DecodeSnapshot(data)
	if err != nil {
		return err
	}
	desired, err := candidate.Manifests()
	if err != nil {
		return err
	}
	graph, err := compileGraph(desired, s.project, s.pools, s.launch)
	if err != nil {
		return err
	}
	if err := s.store.CheckDesiredSnapshot(ctx, revision, candidate.Revision, desired, graph.bindingTargets()); err != nil {
		return err
	}
	return s.upgrade.Schedule(ctx, revision.Commit, candidate.Revision, before, desired)
}

func (s *sourceController) restore(ctx context.Context) (sourceSpec, error) {
	revision, data, err := s.store.ActiveSnapshot(ctx)
	if err != nil {
		return sourceSpec{}, err
	}
	active := sourceSpec{Revision: revision, Reason: "waiting_for_source"}
	if len(data) == 0 {
		return active, nil
	}
	set, err := manifest.DecodeSnapshot(data)
	if err != nil {
		return sourceSpec{}, journal.ErrWrongJournal
	}
	active.graph, err = s.compile(set)
	if err != nil {
		active.Reason = "stored_snapshot_out_of_scope"
	}
	return active, nil
}

func (s *sourceController) accept(ctx context.Context, active sourceSpec, candidate gitsource.Snapshot) sourceSpec {
	active.Fresh, active.Reason = false, "candidate_invalid"
	set, err := candidate.Manifests()
	if err != nil {
		return active
	}
	g, err := s.compile(set)
	if err != nil {
		if errors.Is(err, errManagementUnavailable) && s.upgrade != nil {
			active.Reason = "management_upgrade_candidate"
		}
		return active
	}
	revision, err := s.store.ActivateDesiredSnapshot(ctx, active.Revision, candidate.Revision, set, g.bindingTargets())
	if err != nil {
		active.Reason = "candidate_rejected"
		return active
	}
	active.Revision, active.graph = revision, g
	active.Fresh, active.Reason = true, ""
	return active
}

func (s *sourceController) compile(set manifest.Set) (*graph, error) {
	g, err := compileGraph(set, s.project, s.pools, s.launch)
	if err != nil || s.managementIdentity == "" {
		return g, err
	}
	identity, err := set.ManagementIdentity()
	if err != nil || identity != s.managementIdentity {
		return nil, errManagementUnavailable
	}
	g.handedOff = true
	return g, nil
}

func publishSource(ctx context.Context, r controller.Runtime, current sourceSpec) error {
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

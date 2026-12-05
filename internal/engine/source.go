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
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

const sourceType = "ActiveSnapshots.incus-ops.io"
const sourceID = "active"

var errSnapshotScope = errors.New("manifest snapshot exceeds the configured project or pool scope")

type sourceSpec struct {
	Revision  journal.Revision
	Candidate string
	Fresh     bool
	Reason    string
	graph     *graph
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
	git      *gitsource.Source
	store    *journal.Journal
	project  string
	pools    []string
	interval time.Duration
	metrics  *telemetry.Reconcile
	launch   reconcile.LaunchConfig
}

func (s *sourceController) Name() string               { return "GitSnapshotController" }
func (s *sourceController) Inputs() []controller.Input { return nil }

func (s *sourceController) Outputs() []controller.Output {
	return []controller.Output{{Type: sourceType, Kind: controller.OutputExclusive}}
}

func (s *sourceController) Run(ctx context.Context, r controller.Runtime, _ *zap.Logger) error {
	previous, err := s.store.Active(ctx)
	if err != nil {
		return err
	}
	last := sourceSpec{Revision: previous, Reason: "waiting_for_source"}
	s.metrics.Source(false, time.Time{})
	// Revoke any in-memory source authority left over from a controller restart.
	if err := publishSource(ctx, r, last); err != nil {
		return err
	}
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		result, err := s.git.PollFromAccepted(ctx, last.Revision.Commit)
		if ctx.Err() != nil {
			return nil
		}
		last.Candidate = result.FetchedRevision
		switch {
		case err != nil || !result.Fresh:
			last.Fresh, last.Reason = false, "source_unverified"
		case last.graph != nil && last.Revision.Commit == result.Snapshot.Revision:
			last.Fresh, last.Reason = true, ""
		default:
			last = s.accept(ctx, last, result.Snapshot)
		}
		if err := publishSource(ctx, r, last); err != nil {
			return err
		}
		s.metrics.Source(last.Fresh, time.Now())
		r.ResetRestartBackoff()
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (s *sourceController) accept(ctx context.Context, active sourceSpec, candidate gitsource.Snapshot) sourceSpec {
	active.Fresh, active.Reason = false, "candidate_invalid"
	set, err := candidate.Manifests()
	if err != nil {
		return active
	}
	g, err := compileGraph(set, s.project, s.pools, s.launch)
	if err != nil {
		return active
	}
	revision, err := s.store.ActivateSnapshotWithBindings(ctx, active.Revision, candidate.Revision, len(g.nodes), g.bindingTargets())
	if err != nil {
		active.Reason = "candidate_rejected"
		return active
	}
	active.Revision, active.graph = revision, g
	active.Fresh, active.Reason = true, ""
	return active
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

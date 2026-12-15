package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/management"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

var errManagementUnavailable = errors.New("management deployment handoff unavailable")

type managementCoordinator interface {
	Maintain(ctx context.Context) (management.HandoffState, error)
	Supersede(ctx context.Context, commit string) error
	Schedule(ctx context.Context, previousCommit, commit string, previous, desired manifest.Set) error
	HandoffSettled() bool
}

type handoffCandidate struct {
	Active         journal.Revision
	ActiveValid    bool
	Commit         string
	Desired        manifest.Set
	BindingTargets []manifest.Identity
}

type managementHandoff interface {
	Maintain(ctx context.Context) (management.HandoffState, error)
	Supersede(ctx context.Context, commit string) error
	Schedule(ctx context.Context, candidate handoffCandidate) error
}

type successorActivator interface {
	activateSuccessor(ctx context.Context, previousCommit, commit string, set manifest.Set) error
}

// managementLifecycle owns the management-role handoff lifecycle behind an
// explicit service boundary backed by the existing management package and its
// persisted plan. GitSnapshotController remains the sole snapshot admission
// and journal activation authority.
type managementLifecycle struct {
	coordinator managementCoordinator
	store       *journal.Journal
	dir         string
	identity    string
}

func (m *managementLifecycle) Dir() string {
	return m.dir
}

func (m *managementLifecycle) HandoffSettled() bool {
	return m.coordinator.HandoffSettled()
}

func (m *managementLifecycle) Maintain(ctx context.Context) (management.HandoffState, error) {
	return m.coordinator.Maintain(ctx)
}

func (m *managementLifecycle) Supersede(ctx context.Context, commit string) error {
	return m.coordinator.Supersede(ctx, commit)
}

func (m *managementLifecycle) Schedule(ctx context.Context, candidate handoffCandidate) error {
	if !candidate.ActiveValid {
		return fmt.Errorf("%w: the active snapshot does not match the running management identity", errManagementUnavailable)
	}
	revision, data, err := m.store.ActiveSnapshot(ctx)
	if err != nil || revision != candidate.Active || len(data) == 0 {
		return fmt.Errorf("%w: the active journal snapshot changed or is unavailable", errManagementUnavailable)
	}
	before, err := manifest.DecodeSnapshot(data)
	if err != nil {
		return fmt.Errorf("decode active snapshot: %w", err)
	}
	if removed, ok := before.Cluster().RemovedMembers(candidate.Desired.Cluster()); ok {
		// The successor drops the members on its first start. Prove that
		// they are empty before the roles stop.
		if err := m.store.CheckRemoveMember(ctx, revision, removed, candidate.Desired); err != nil {
			return fmt.Errorf("remove cluster member: %w", err)
		}
	} else {
		if err := m.store.CheckDesiredSnapshot(ctx, revision, candidate.Commit, candidate.Desired, candidate.BindingTargets); err != nil {
			return fmt.Errorf("check candidate snapshot: %w", err)
		}
		if cluster := candidate.Desired.Cluster(); cluster != nil {
			// The successor migrates this journal on its first start. Plan the
			// migration now, before the handoff stops both roles.
			migration := journal.ClusterMigration{Members: cluster.CompileEnrollments(), Original: cluster.StandaloneMember,
				Pools: slices.Clone(cluster.Member(cluster.StandaloneMember).Pools)}
			if _, err := m.store.CheckClusterMigration(ctx, migration, candidate.Desired); err != nil {
				return fmt.Errorf("cluster switch: %w", err)
			}
		}
	}
	if err := m.coordinator.Schedule(ctx, revision.Commit, candidate.Commit, before, candidate.Desired); err != nil {
		return identityChange(before, candidate.Desired, err)
	}
	return nil
}

// identityChange prefixes a handoff refused because the change is not one a
// handoff makes with the shortened management identities it would move
// between, so the operator can compare them with the bootstrap identity. A
// supported upgrade that failed a check keeps its own cause. Identities are
// configuration digests and carry no secret material.
func identityChange(before, desired manifest.Set, err error) error {
	if _, transition := desired.ManagementTransition(before); transition == nil {
		return err
	}
	from, fromErr := before.ManagementIdentity()
	to, toErr := desired.ManagementIdentity()
	if fromErr != nil || toErr != nil || from == to {
		return err
	}
	return fmt.Errorf("management identity changes from %s to %s: %w", shortIdentity(from), shortIdentity(to), err)
}

func shortIdentity(identity string) string {
	if len(identity) > 12 {
		return identity[:12]
	}
	return identity
}

// Resume proves that the exact authorized successor reopened the original
// journal, delegates activation of the exact approved revision to the snapshot
// controller, and marks the successor online before Git polling begins.
func (m *managementLifecycle) Resume(ctx context.Context, activator successorActivator) error {
	root, err := os.OpenRoot(m.dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	p, err := management.ReadPlan(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !p.AwaitingSuccessor(m.identity) {
		return nil
	}
	set, err := p.Desired()
	if err != nil {
		return err
	}
	if err := activator.activateSuccessor(ctx, p.PreviousCommit, p.Commit, set); err != nil {
		return err
	}
	return management.MarkOnline(root, p)
}

// ResumeManagement proves that the successor reopened the original journal.
// It installs the exact authorized revision before polling Git, which may
// already contain a subsequent update.
func (r *Runtime) ResumeManagement(ctx context.Context) error {
	if r.management == nil {
		return nil
	}
	return r.management.Resume(ctx, r.source)
}

// ClusterConfigCheck returns the check a management handoff runs on the
// -cluster-config file it stages for the reconciler of deployment.
func ClusterConfigCheck(deployment uuid.UUID) func([]byte) error {
	return func(data []byte) error {
		_, err := ParseClusterConfig(bytes.NewReader(data), deployment)
		return err
	}
}

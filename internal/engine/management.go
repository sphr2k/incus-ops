package engine

import (
	"context"
	"errors"
	"os"

	"github.com/sphr2k/incus-ops/internal/management"
)

// ResumeManagement proves that the successor reopened the original journal.
// It installs the exact authorized revision before polling Git, which may
// already contain a subsequent update.
func (r *Runtime) ResumeManagement(ctx context.Context) error {
	s := r.source
	root, err := os.OpenRoot(s.upgrade.Dir)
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
	if !p.AwaitingSuccessor(s.managementIdentity) {
		return nil
	}
	set, err := p.Desired()
	if err != nil {
		return err
	}
	g, err := s.compile(set)
	if err != nil {
		return err
	}
	rev, _, err := r.store.ActiveSnapshot(ctx)
	if err != nil {
		return err
	}
	if rev.Commit != p.PreviousCommit && rev.Commit != p.Commit {
		return errManagementUnavailable
	}
	if _, err := r.store.ActivateDesiredSnapshot(ctx, rev, p.Commit, set, g.bindingTargets()); err != nil {
		return err
	}
	return management.MarkOnline(root, p)
}

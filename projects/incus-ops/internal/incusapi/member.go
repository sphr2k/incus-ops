package incusapi

import (
	"context"
	"errors"
	"regexp"
	"slices"
)

var ErrClusterMember = errors.New("single-member cluster scope is not satisfied")
var validMember = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,62}$`)

// CheckMemberInventory verifies locality before the runtime opens its journal.
// This mode is limited to existing dir pools and a project on one member.
func (w *Writer) CheckMemberInventory(ctx context.Context, pools []string) error {
	if w.member == "" {
		return nil
	}
	if len(pools) == 0 || w.CheckVolumeProject(ctx) != nil {
		return ErrClusterMember
	}
	if _, err := w.ListInstances(ctx); err != nil {
		return err
	}
	for _, name := range pools {
		pool, _, err := w.GetPool(ctx, name)
		if err != nil || pool == nil || pool.Driver != "dir" || pool.Status != "Created" || !slices.Contains(pool.Locations, w.member) {
			return ErrClusterMember
		}
		if _, err := w.ListCustomVolumes(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) checkInstanceMember(ctx context.Context, name string) error {
	if w.member == "" {
		return nil
	}
	if _, _, err := w.GetInstance(ctx, name); err != nil {
		return errors.Join(ErrNotDispatched, err)
	}
	return nil
}

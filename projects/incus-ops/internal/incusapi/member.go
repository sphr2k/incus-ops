package incusapi

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"

	"github.com/lxc/incus/v7/shared/api"
)

var ErrClusterMember = errors.New("single-member cluster scope is not satisfied")
var validMember = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,62}$`)

// CheckMemberInventory verifies locality before the runtime opens its journal.
// This mode is limited to existing dir pools and a project on one member.
// A mismatch that waiting does not fix is ErrClusterMember: no approved
// pool, a project without its own storage volumes, a missing pool, one that
// is not a dir pool or not on this member, or a foreign inventory entry. A
// failed or refused read, and a pool that is not created yet, are
// ErrMemberUnavailable.
func (w *Writer) CheckMemberInventory(ctx context.Context, pools []string) error {
	if w.member == "" {
		return nil
	}
	if len(pools) == 0 {
		return ErrClusterMember
	}
	if err := w.CheckVolumeProject(ctx); err != nil {
		return inventoryError(err)
	}
	if _, err := w.ListInstances(ctx); err != nil {
		return inventoryError(err)
	}
	for _, name := range pools {
		pool, _, err := w.GetPool(ctx, name)
		switch {
		case err != nil:
			return inventoryError(err)
		case pool == nil || pool.Driver != "dir" || !slices.Contains(pool.Locations, w.member):
			return ErrClusterMember
		case pool.Status != "Created":
			return ErrMemberUnavailable
		}
		if _, err := w.ListCustomVolumes(ctx, name); err != nil {
			return inventoryError(err)
		}
	}
	return nil
}

// inventoryError keeps a scope mismatch, or a read Incus refused, a
// rejection; a read that failed or did not answer is a transient
// unavailability.
func inventoryError(err error) error {
	var status api.StatusError
	if errors.Is(err, ErrClusterMember) || errors.Is(err, ErrUnsafeMutation) ||
		(errors.As(err, &status) && status.Status() < http.StatusInternalServerError && status.Status() != http.StatusTooManyRequests) {
		return errors.Join(ErrClusterMember, err)
	}
	return errors.Join(ErrMemberUnavailable, err)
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

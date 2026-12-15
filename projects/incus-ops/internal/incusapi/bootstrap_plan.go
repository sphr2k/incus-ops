package incusapi

import (
	"context"
	"net/http"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

type BootstrapObservation struct {
	Action, Blocker, Approval string
	Fields                    []BootstrapFieldChange
	Live                      any
}

type BootstrapFieldChange struct {
	Field  string `json:"field"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// ObserveBootstrapProject verifies that the project OpenTofu provisioned
// exists. Bootstrap never creates or changes it.
func (w *Writer) ObserveBootstrapProject(ctx context.Context, name string) BootstrapObservation {
	live, tag, err := w.server.WithContext(ctx).GetProject(name)
	if err != nil || live == nil || live.Name != name {
		return BootstrapObservation{Action: "blocked", Blocker: "project does not exist; provision it with OpenTofu", Live: tag}
	}
	return BootstrapObservation{Action: "unchanged", Live: tag}
}

// ObserveBootstrapPool verifies a pool OpenTofu provisioned.
func (w *Writer) ObserveBootstrapPool(ctx context.Context, name string) BootstrapObservation {
	pool, tag, err := w.GetPool(ctx, name)
	if err != nil || !PoolManaged(pool, name) {
		return BootstrapObservation{Action: "blocked", Blocker: "pool does not exist; provision it with OpenTofu", Live: tag}
	}
	return BootstrapObservation{Action: "unchanged", Live: tag}
}

// ObserveBootstrapNetwork verifies a network OpenTofu provisioned, as seen
// from the deployment project.
func (w *Writer) ObserveBootstrapNetwork(ctx context.Context, name string) BootstrapObservation {
	live, tag, err := w.GetNetwork(ctx, name)
	return compareBootstrapNetwork(live, tag, err, name)
}

// compareBootstrapNetwork is the pure decision for a referenced network.
func compareBootstrapNetwork(live *api.Network, tag string, err error, name string) BootstrapObservation {
	if err != nil || !networkUsable(live, name) {
		return BootstrapObservation{Action: "blocked", Blocker: "network does not exist or is not visible in the project; provision it with OpenTofu"}
	}
	return BootstrapObservation{Action: "unchanged", Live: []any{tag, live.Writable()}}
}

func (w *Writer) ObserveBootstrapVolume(ctx context.Context, pool, name string, owner uuid.UUID, identity string, handedOff bool) BootstrapObservation {
	live, tag, err := w.GetCustomVolume(ctx, pool, name)
	return compareBootstrapVolume(live, tag, err, w.Project(), name, owner, identity, handedOff)
}

// compareBootstrapVolume is the pure decision for a management control
// volume. Bootstrap creates a missing volume before authorization only; a
// handed-off volume is retained and never recreated.
func compareBootstrapVolume(live *api.StorageVolume, tag string, err error, project, name string, owner uuid.UUID, identity string, handedOff bool) BootstrapObservation {
	if api.StatusErrorCheck(err, http.StatusNotFound) && !handedOff {
		return BootstrapObservation{Action: "create"}
	}
	if err != nil || live == nil || live.Name != name || live.Type != "custom" ||
		live.ContentType != "filesystem" || live.Config[BootstrapOwnerKey] != owner.String() ||
		live.Config[BootstrapIdentityKey] != identity || live.Config["security.shifted"] != "true" ||
		(live.Project != "" && live.Project != project) {
		return BootstrapObservation{Action: "blocked", Blocker: "volume is unavailable or has conflicting ownership", Live: tag}
	}
	return BootstrapObservation{Action: "unchanged", Live: tag}
}

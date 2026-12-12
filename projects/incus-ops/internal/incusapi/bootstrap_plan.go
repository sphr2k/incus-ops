package incusapi

import (
	"context"
	"maps"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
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

// ObserveBootstrapProject verifies the project OpenTofu provisioned. A
// missing project or a missing required setting blocks bootstrap; bootstrap
// never creates or changes it.
func (w *Writer) ObserveBootstrapProject(ctx context.Context, name string, required api.ProjectPut) BootstrapObservation {
	live, tag, err := w.server.WithContext(ctx).GetProject(name)
	if err != nil || live == nil || live.Name != name {
		return BootstrapObservation{Action: "blocked", Blocker: "project does not exist; provision it with OpenTofu", Live: tag}
	}
	observed := BootstrapObservation{Action: "unchanged", Live: tag}
	for _, key := range slices.Sorted(maps.Keys(required.Config)) {
		if before := live.Config[key]; before != required.Config[key] {
			observed.Fields = append(observed.Fields, BootstrapFieldChange{Field: key, Before: before, After: required.Config[key]})
		}
	}
	if len(observed.Fields) != 0 {
		observed.Action, observed.Blocker = "blocked", "project lacks a required setting; set it with OpenTofu"
	}
	return observed
}

// ObserveBootstrapPool verifies a pool OpenTofu provisioned.
func (w *Writer) ObserveBootstrapPool(ctx context.Context, name, driver string) BootstrapObservation {
	pool, tag, err := w.GetPool(ctx, name)
	if err != nil || !PoolManaged(pool, name, driver) {
		return BootstrapObservation{Action: "blocked", Blocker: "pool does not exist or has another driver; provision it with OpenTofu", Live: tag}
	}
	return BootstrapObservation{Action: "unchanged", Live: tag}
}

// ObserveBootstrapNetwork verifies a network OpenTofu provisioned.
func (w *Writer) ObserveBootstrapNetwork(ctx context.Context, declared manifest.Network) BootstrapObservation {
	live, err := w.networkClient(ctx, declared)
	return compareBootstrapNetwork(live, err, declared)
}

// compareBootstrapNetwork is the pure decision for a declared network.
func compareBootstrapNetwork(live *api.Network, err error, declared manifest.Network) BootstrapObservation {
	if err == nil && networkMatches(live, declared) {
		// Native network reads may lack an ETag. Hash only the configuration
		// used by the bootstrap visibility checks.
		return BootstrapObservation{Action: "unchanged", Live: live.Writable()}
	}
	return BootstrapObservation{Action: "blocked", Blocker: "network does not exist, has another type or is not visible; provision it with OpenTofu"}
}

func (w *Writer) ObserveBootstrapFallbackNetwork(ctx context.Context, name string) BootstrapObservation {
	live, tag, err := w.server.WithContext(ctx).GetNetwork(name)
	if err != nil || live == nil || !live.Managed || live.Name != name {
		return BootstrapObservation{Action: "blocked", Blocker: "fallback network is unavailable in the declared project"}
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

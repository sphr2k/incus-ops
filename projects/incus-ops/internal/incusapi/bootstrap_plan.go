package incusapi

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"strings"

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

func (w *Writer) ObserveBootstrapProject(ctx context.Context, name string, owner uuid.UUID, desired api.ProjectPut, handedOff bool) BootstrapObservation {
	live, tag, err := w.server.WithContext(ctx).GetProject(name)
	if api.StatusErrorCheck(err, http.StatusNotFound) && !handedOff {
		return BootstrapObservation{Action: "create"}
	}
	if err != nil || live == nil || live.Name != name || live.Config[projectOwnerKey] != owner.String() || !ExactETag(tag) {
		return BootstrapObservation{Action: "blocked", Blocker: "project is unavailable or owned by another writer", Live: tag}
	}
	action := "unchanged"
	if !handedOff && !projectMatches(live, name, owner, desired) {
		action = "update"
	}
	observed := BootstrapObservation{Action: action, Live: tag}
	if action == "update" {
		for key, after := range desired.Config {
			before := live.Config[key]
			if strings.HasPrefix(key, "features.") && before != after &&
				(before == "" || before == "true" || before == "false") && (after == "true" || after == "false") {
				observed.Fields = append(observed.Fields, BootstrapFieldChange{Field: key, Before: before, After: after})
			}
		}
		sort.Slice(observed.Fields, func(i, j int) bool { return observed.Fields[i].Field < observed.Fields[j].Field })
	}
	return observed
}

func (w *Writer) ObserveBootstrapPool(ctx context.Context, name, driver string, owner uuid.UUID, existing bool, approvals []string, handedOff bool) BootstrapObservation {
	if !handedOff && driver != "dir" {
		return BootstrapObservation{Action: "blocked", Blocker: "bootstrap requires a dir pool"}
	}
	pool, tag, err := w.GetPool(ctx, name)
	if existing {
		if err != nil || !PoolManaged(pool, owner, name, driver, true) {
			return BootstrapObservation{Action: "blocked", Blocker: "existing pool is unavailable or has an incompatible driver", Live: tag}
		}
		return BootstrapObservation{Action: "unchanged", Live: tag}
	}
	if api.StatusErrorCheck(err, http.StatusNotFound) && !handedOff {
		if w.member != "" {
			return BootstrapObservation{Action: "blocked", Blocker: "a member-scoped deployment needs an existing pool"}
		}
		return BootstrapObservation{Action: "create"}
	}
	if err != nil {
		return BootstrapObservation{Action: "blocked", Blocker: "pool is unavailable"}
	}
	return compareBootstrapPool(pool, tag, name, driver, owner, approvals, handedOff)
}

func compareBootstrapPool(pool *api.StoragePool, tag, name, driver string, owner uuid.UUID, approvals []string, handedOff bool) BootstrapObservation {
	if pool == nil || pool.Name != name || pool.Driver != driver || pool.Status != api.StoragePoolStatusCreated || !ExactETag(tag) {
		return BootstrapObservation{Action: "blocked", Blocker: "pool is unavailable or has an incompatible driver", Live: tag}
	}
	if PoolManaged(pool, owner, name, driver, false) || handedOff {
		return BootstrapObservation{Action: "unchanged", Live: tag}
	}
	marker, backing := pool.Config[poolOwnerKey], pool.Config[poolBackingKey]
	if backing != "" || (marker != "" && marker != owner.String()) {
		return BootstrapObservation{Action: "blocked", Blocker: "pool ownership or backing conflicts with bootstrap", Live: tag}
	}
	if marker == "" {
		digest := poolApproval(pool, owner, tag)
		if !slices.Contains(approvals, digest) {
			return BootstrapObservation{Action: "blocked", Blocker: "pool adoption needs approval", Approval: digest, Live: tag}
		}
	}
	return BootstrapObservation{Action: "update", Live: tag}
}

func (w *Writer) ObserveBootstrapNetwork(ctx context.Context, declared manifest.Network, owner uuid.UUID, projectMissing, handedOff bool) BootstrapObservation {
	project := declared.Spec.Project
	if project != api.ProjectDefaultName && project != w.Project() {
		return BootstrapObservation{Action: "blocked", Blocker: "network project is out of scope"}
	}
	client := w.server.WithContext(ctx).UseProject(project)
	live, tag, err := client.GetNetwork(declared.Metadata.Name)
	creatable := (project == api.ProjectDefaultName || client.HasExtension("projects_networks")) &&
		(declared.Spec.Type != "ovn" || client.HasExtension("network_type_ovn"))
	return compareBootstrapNetwork(networkView{live: live, tag: tag, err: err,
		missing:   api.StatusErrorCheck(err, http.StatusNotFound) || (projectMissing && project == w.Project()),
		creatable: creatable, memberScoped: w.member != ""}, declared, owner, handedOff)
}

// networkView is a read-only observation of a declared network.
type networkView struct {
	live *api.Network
	tag  string
	err  error
	// missing reports that the network does not exist yet, including in a
	// project that bootstrap still creates.
	missing bool
	// creatable reports that the server supports the network in its project.
	creatable    bool
	memberScoped bool
}

// compareBootstrapNetwork is the pure decision for a declared network.
func compareBootstrapNetwork(view networkView, declared manifest.Network, owner uuid.UUID, handedOff bool) BootstrapObservation {
	if view.missing && !declared.Spec.Existing && !handedOff && view.creatable {
		if view.memberScoped {
			return BootstrapObservation{Action: "blocked", Blocker: "a member-scoped deployment needs an existing network"}
		}
		return BootstrapObservation{Action: "create"}
	}
	if view.err == nil && networkMatches(view.live, declared, owner) {
		// Native network reads may lack an ETag. Hash only the configuration
		// used by the bootstrap visibility and ownership checks.
		return BootstrapObservation{Action: "unchanged", Live: view.live.Writable()}
	}
	return BootstrapObservation{Action: "blocked", Blocker: "network is unavailable, incompatible or owned by another writer", Live: view.tag}
}

func (w *Writer) ObserveBootstrapFallbackNetwork(ctx context.Context, name string, projectWillInherit bool) BootstrapObservation {
	client := w.server.WithContext(ctx)
	if projectWillInherit {
		client = client.UseProject(api.ProjectDefaultName)
	}
	live, tag, err := client.GetNetwork(name)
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

package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"slices"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// LivePlan holds the public bootstrap comparison. Native payloads and ETags
// participate in the fingerprint but are never printed or written to disk.
type LivePlan struct {
	Revision    string          `json:"revision"`
	Endpoint    string          `json:"endpoint"`
	ServerPin   string          `json:"serverPin"`
	Resources   []PlannedChange `json:"resources"`
	Credentials []string        `json:"credentialDestinations"`
	Digest      string          `json:"digest"`
}

type ApplyResult struct {
	Revision string   `json:"revision"`
	Project  string   `json:"project"`
	Status   string   `json:"status"`
	Plan     LivePlan `json:"plan"`
}

type PlannedChange struct {
	Kind     string                          `json:"kind"`
	Name     string                          `json:"name"`
	Scope    string                          `json:"scope"`
	Action   string                          `json:"action"`
	Blocker  string                          `json:"blocker,omitempty"`
	Approval string                          `json:"approval,omitempty"`
	Fields   []incusapi.BootstrapFieldChange `json:"fields,omitempty"`
}

func (p LivePlan) Blocked() bool {
	return slices.ContainsFunc(p.Resources, func(change PlannedChange) bool { return change.Action == "blocked" })
}

func (p LivePlan) includesNetwork(scope, name string) bool {
	return slices.ContainsFunc(p.Resources, func(change PlannedChange) bool {
		return change.Kind == "Network" && change.Scope == scope && change.Name == name
	})
}

func (d deployment) livePlan(ctx context.Context, cfg Options, set manifest.Set, plan manifest.BootstrapPlan, pin []byte) LivePlan {
	review := LivePlan{Revision: cfg.Revision, Endpoint: cfg.Endpoint,
		ServerPin: digestBytes(pin), Credentials: []string{}}
	var observations []any
	add := func(kind, name, scope string, observed incusapi.BootstrapObservation) {
		review.Resources = append(review.Resources, PlannedChange{
			Kind: kind, Name: name, Scope: scope, Action: observed.Action,
			Blocker: observed.Blocker, Approval: observed.Approval, Fields: observed.Fields,
		})
		observations = append(observations, observed.Live)
	}
	// The reconciler binds its journal to this ID. Bootstrap keeps a valid
	// existing ID and creates it only when it is absent.
	add("ClusterID", incusapi.ClusterIDKey, "server", d.writer.ObserveClusterID(ctx))
	scope := set.Project.Metadata.Name
	project := set.Project.Spec.Incus
	projectState := d.writer.ObserveBootstrapProject(ctx, scope, d.state.Owner,
		api.ProjectPut{Description: project.Description, Config: project.Config}, d.state.Authorized)
	add("Project", scope, "server", projectState)
	var rootPoolState string
	for _, pool := range set.StoragePools {
		if slices.Contains(plan.Pools, pool.Metadata.Name) {
			observed := d.writer.ObserveBootstrapPool(ctx, pool.Metadata.Name, pool.Spec.Incus.Driver, d.state.Owner, pool.Spec.Existing, cfg.PoolApprovals, d.state.Authorized)
			add("StoragePool", pool.Metadata.Name, "server", observed)
			if pool.Metadata.Name == d.layout.pool {
				rootPoolState = observed.Action
			}
		}
	}
	for _, network := range plan.Networks {
		add("Network", network.Metadata.Name, network.Spec.Project, d.writer.ObserveBootstrapNetwork(ctx, network, d.state.Owner,
			projectState.Action == "create", d.state.Authorized))
	}
	if cfg.Network != "" {
		effectiveScope := scope
		if project.Config["features.networks"] != "true" {
			effectiveScope = api.ProjectDefaultName
		}
		// Platform apply creates declared networks before checking the
		// fallback. Reuse the same observation when both roles share it.
		if !review.includesNetwork(effectiveScope, cfg.Network) {
			add("Network", cfg.Network, effectiveScope, d.writer.ObserveBootstrapFallbackNetwork(ctx, cfg.Network,
				projectState.Action == "create" && effectiveScope == api.ProjectDefaultName))
		}
	}
	volumes := make(map[string]bool)
	for _, name := range controlVolumes {
		volumes[name] = true
	}
	if consumer := set.IncusOps.Spec.MetricsConsumer; consumer != nil {
		volumes[manifest.IncusMetricsVolume(consumer.Name)] = true
	}
	for _, files := range d.layout.files {
		for _, file := range files {
			volumes[file.local.Volume] = true
			review.Credentials = append(review.Credentials, file.target())
		}
	}
	slices.Sort(review.Credentials)
	names := make([]string, 0, len(volumes))
	for name := range volumes {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if projectState.Action == "create" || rootPoolState == "create" {
			add("StorageVolume", name, scope, incusapi.BootstrapObservation{Action: "create"})
			continue
		}
		add("StorageVolume", name, scope, d.writer.ObserveBootstrapVolume(ctx, d.layout.pool, name, d.state.Owner, d.identity, d.state.Authorized))
	}
	for index, role := range d.layout.roles {
		if projectState.Action == "create" {
			add("Instance", role.Name, scope, incusapi.BootstrapObservation{Action: "create"})
			continue
		}
		live, tag, err := d.writer.GetInstance(ctx, role.Name)
		native := incusapi.BootstrapObservation{Action: "blocked", Blocker: "management instance is unavailable or conflicts with bootstrap", Live: tag}
		switch {
		case api.StatusErrorCheck(err, http.StatusNotFound) && !d.state.Authorized:
			native.Action, native.Blocker = "create", ""
		case err == nil && live != nil && d.reviewRole(ctx, cfg, set, index, live):
			native.Live = []any{tag, live.StatusCode, live.Config["volatile.base_image"]}
			switch live.StatusCode {
			case api.Running:
				native.Action, native.Blocker = "unchanged", ""
			case api.Stopped:
				native.Action, native.Blocker = "update", ""
				native.Fields = []incusapi.BootstrapFieldChange{{Field: "power", Before: "stopped", After: "running"}}
			}
			desired := map[string]string(role.Config)
			for _, change := range ownership.InstanceLimitChanges(live.Config, &desired) {
				native.Fields = append(native.Fields, incusapi.BootstrapFieldChange{
					Field: change.Key, Before: change.Before, After: change.After,
				})
				if native.Action == "unchanged" {
					native.Action = "update"
				}
			}
		}
		add("Instance", role.Name, scope, native)
	}
	data, err := json.Marshal([]any{review, d.state, observations})
	if err != nil {
		// All observations are native API types with deterministic JSON.
		// Fail closed if a new observation type cannot be represented.
		review.Resources = append(review.Resources, PlannedChange{Action: "blocked", Blocker: "cannot fingerprint the bootstrap plan"})
		return review
	}
	review.Digest = digestBytes(data)
	return review
}

func (d deployment) reviewRole(ctx context.Context, cfg Options, set manifest.Set, index int, live *api.Instance) bool {
	if live.Config[incusapi.BootstrapOwnerKey] != d.state.Owner.String() ||
		live.Config[incusapi.BootstrapIdentityKey] != d.identity {
		return false
	}
	fingerprint := live.Config["volatile.base_image"]
	process, err := d.writer.OCIImageProcess(ctx, fingerprint)
	if err != nil || process.User.UID == 0 || process.User.GID == 0 {
		return false
	}
	for i := range d.layout.roles {
		role := &d.layout.roles[i]
		role.Config = maps.Clone(role.Config)
		role.Devices = maps.Clone(role.Devices)
		defaults := process.Defaults()
		role.Config["oci.uid"] = defaults["oci.uid"]
		role.Config["oci.gid"] = defaults["oci.gid"]
	}
	d.commands(cfg, set, fingerprint)
	return bootstrapRoleMatches(live, d.layout.roles[index], d.writer.Project())
}

func digestBytes(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

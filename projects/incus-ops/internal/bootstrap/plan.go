package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/managementplan"
	"github.com/sphr2k/incus-ops/internal/manifest"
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

// planReader is the read-only native view of a bootstrap review. The review
// receives only this view, so it cannot write to Incus. Its one write is the
// local checkpoint reservation in reservePlan, before the review starts.
type planReader interface {
	Project() string
	GetInstance(context.Context, string) (*api.Instance, string, error)
	OCIImageProcess(context.Context, string) (incusapi.OCIProcess, error)
	ObserveBootstrapProject(context.Context, string, uuid.UUID, api.ProjectPut, bool) incusapi.BootstrapObservation
	ObserveBootstrapPool(context.Context, string, string, uuid.UUID, bool, []string, bool) incusapi.BootstrapObservation
	ObserveBootstrapNetwork(context.Context, manifest.Network, uuid.UUID, bool, bool) incusapi.BootstrapObservation
	ObserveBootstrapFallbackNetwork(context.Context, string, bool) incusapi.BootstrapObservation
	ObserveBootstrapVolume(context.Context, string, string, uuid.UUID, string, bool) incusapi.BootstrapObservation
}

var _ planReader = (*incusapi.Writer)(nil)

// livePlan observes the management subset read-only and plans it with the
// decisions that the runtime shares: the pool, network and volume decisions
// of incusapi and the management role decision of managementplan.
func (d deployment) livePlan(ctx context.Context, r planReader, cfg Options, set manifest.Set, plan manifest.BootstrapPlan, pin []byte) LivePlan {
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
	scope := set.Project.Metadata.Name
	project := set.Project.Spec.Incus
	projectState := r.ObserveBootstrapProject(ctx, scope, d.state.Owner,
		api.ProjectPut{Description: project.Description, Config: project.Config}, d.state.Authorized)
	add("Project", scope, "server", projectState)
	var rootPoolState string
	for _, pool := range set.StoragePools {
		if slices.Contains(plan.Pools, pool.Metadata.Name) {
			observed := r.ObserveBootstrapPool(ctx, pool.Metadata.Name, pool.Spec.Incus.Driver, d.state.Owner, pool.Spec.Existing, cfg.PoolApprovals, d.state.Authorized)
			add("StoragePool", pool.Metadata.Name, "server", observed)
			if pool.Metadata.Name == d.layout.pool {
				rootPoolState = observed.Action
			}
		}
	}
	for _, network := range plan.Networks {
		add("Network", network.Metadata.Name, network.Spec.Project, r.ObserveBootstrapNetwork(ctx, network, d.state.Owner,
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
			add("Network", cfg.Network, effectiveScope, r.ObserveBootstrapFallbackNetwork(ctx, cfg.Network,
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
		add("StorageVolume", name, scope, r.ObserveBootstrapVolume(ctx, d.layout.pool, name, d.state.Owner, d.identity, d.state.Authorized))
	}
	for index, role := range d.layout.roles {
		if projectState.Action == "create" {
			add("Instance", role.Name, scope, incusapi.BootstrapObservation{Action: "create"})
			continue
		}
		add("Instance", role.Name, scope, d.observeRole(ctx, r, cfg, set, index))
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

// observeRole reads one management role and plans it with the shared
// management role decision.
func (d deployment) observeRole(ctx context.Context, r planReader, cfg Options, set manifest.Set, index int) incusapi.BootstrapObservation {
	name := d.layout.roles[index].Name
	live, tag, err := r.GetInstance(ctx, name)
	observed := managementplan.Observation{Live: live, NotFound: api.StatusErrorCheck(err, http.StatusNotFound)}
	if err != nil {
		observed.Live = nil
	}
	role := managementplan.Role{Name: name, Project: r.Project(), Owner: d.state.Owner, Identity: d.identity}
	var want *managementplan.Expected
	if observed.Live != nil && role.Classify(live) != managementplan.Foreign {
		want = d.expectRole(ctx, r, cfg, set, index, live)
	}
	decision := role.Bootstrap(observed, d.state.Authorized, want)
	native := incusapi.BootstrapObservation{Action: string(decision.Action), Blocker: decision.Blocker, Fields: decision.Fields, Live: tag}
	if observed.Live != nil {
		native.Live = []any{tag, live.StatusCode, live.Config["volatile.base_image"]}
	}
	return native
}

// expectRole renders the role as this bootstrap would create it from the
// live role's release image. It returns nil if that image has no verifiable
// non-root user.
func (d deployment) expectRole(ctx context.Context, r planReader, cfg Options, set manifest.Set, index int, live *api.Instance) *managementplan.Expected {
	fingerprint := live.Config["volatile.base_image"]
	process, err := r.OCIImageProcess(ctx, fingerprint)
	if err != nil || process.User.UID == 0 || process.User.GID == 0 {
		return nil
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
	want := &managementplan.Expected{Instance: d.layout.roles[index], Mode: managementplan.Reconcile}
	if index == 1 {
		want.Mode = managementplan.Broker
	}
	if cluster := set.Cluster(); cluster != nil {
		want.StandaloneMember = cluster.StandaloneMember
	}
	return want
}

// approve accepts a reviewed plan only while it is still the live plan. The
// digest binds every observation, the checkpoint and the Git revision, so
// any native change since the review makes it stale. A plan with blockers
// is never approved.
func approve(review LivePlan, reviewed string) error {
	if review.Digest == "" || review.Digest != reviewed {
		return errors.New("the reviewed bootstrap plan is stale; run plan bootstrap again")
	}
	if review.Blocked() {
		return errors.New("the reviewed bootstrap plan has blockers")
	}
	return nil
}

func digestBytes(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

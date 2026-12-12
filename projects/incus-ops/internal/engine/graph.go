package engine

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/instancedns"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

type node struct {
	diskImage *manifest.ImageSpec
	key       manifest.Identity
	instance  *manifest.Instance
	volume    *manifest.StorageVolume
	config    *manifest.CompiledInstanceConfig
	binding   *manifest.InstanceBinding
	requires  []observer.Key
	bound     bool
	files     []desiredFile
	filePool  string
	pools     []string
	// member is the enrollment the node is placed on in cluster mode.
	member manifest.MemberEnrollment
}

// Member returns the enrollment a cluster-mode node is placed on. It reports
// false for standalone nodes, which have no member and must not be routed by
// one. A dispatcher targets exactly this member and never another.
func (n node) Member() (manifest.MemberEnrollment, bool) {
	return n.member, n.member.ID != uuid.Nil
}

// observation is the node's own observation key. A cluster instance keeps its
// project-wide key but is observed in its member's inventory.
func (n node) observation() observer.Key {
	key := observation(n.key)
	if member, placed := n.Member(); placed {
		key.Member = member.ID.String()
	}
	return key
}

// memberID scopes member-local requirements; it is empty in standalone mode.
func (n node) memberID() string {
	if member, placed := n.Member(); placed {
		return member.ID.String()
	}
	return ""
}

func (n *node) requireVolume(project, pool, name string) {
	n.addRequirement(observer.Key{Scope: observer.Scope{
		Kind: observer.VolumeType, Project: project, Pool: pool, Member: n.memberID(),
	}, Name: name})
}

type eventKey struct {
	kind resource.Type
	id   resource.ID
}

type graph struct {
	scrapeTargets []manifest.ScrapeTarget
	dns           map[string]policy.DNSGrant
	dnsPlans      map[string]dnsPlan
	certificates  map[string]manifest.Certificate
	registries    []policy.RegistryGrant
	nodes         map[resource.ID]node
	routes        map[eventKey][]resource.ID
	launch        reconcile.LaunchConfig
	pools         map[string]manifest.StoragePool
	networks      map[string]manifest.Network
	project       *manifest.Project
	incusOps      *manifest.IncusOps
	handedOff     bool
	// protected lists the credential sources no workload may project.
	protected material.ProtectedIndex
	// dopplerProviders are the declared Doppler configs with their tokens.
	dopplerProviders []policy.DopplerSource
	// members is the enrollment the graph was compiled for; nil standalone.
	members []manifest.MemberEnrollment
}

func (g *graph) clustered() bool { return len(g.members) != 0 }

// observationOf resolves the one observation key of a native object. A
// desired node uses its own member; any other instance uses the member its
// journal operation was pinned to, which recorded supplies on demand. In
// cluster mode an unknown member reports false: a member-less key names a
// scope no member observer fills, so a miss there proves nothing.
func (g *graph) observationOf(key manifest.Identity, recorded func() string) (observer.Key, bool) {
	if n, desired := g.nodes[nativeID(key)]; desired {
		return n.observation(), true
	}
	target := observation(key)
	if !g.clustered() {
		return target, true
	}
	if key.Kind == manifest.StorageVolumeKind {
		return target, key.Member != ""
	}
	if recorded != nil {
		target.Member = recorded()
	}
	return target, target.Member != ""
}

// instanceScopes are the instance inventories the graph depends on: one per
// enrolled member in cluster mode, else the project-wide one.
func (g *graph) instanceScopes(project string) []observer.Scope {
	if !g.clustered() {
		return []observer.Scope{{Project: project, Kind: observer.InstanceType}}
	}
	scopes := make([]observer.Scope, 0, len(g.members))
	for _, member := range g.members {
		scopes = append(scopes, observer.Scope{Project: project, Kind: observer.InstanceType, Member: member.ID.String()})
	}
	return scopes
}

// recordedMember is the member a cluster instance operation was pinned to.
func recordedMember(entry journal.Entry) string {
	if entry.Pending != nil && entry.Pending.Member != "" {
		return entry.Pending.Member
	}
	if entry.Applied != nil {
		return entry.Applied.Member
	}
	return ""
}

func (g *graph) managementPending() bool {
	return g.incusOps != nil && !g.handedOff
}

func (g *graph) managementRole(key manifest.Identity) bool {
	return g.incusOps != nil && key.Kind == manifest.InstanceKind && key.Project == g.incusOps.Metadata.Project &&
		(key.Name == g.incusOps.Spec.ReconcilerRef.Name || key.Name == g.incusOps.Spec.BrokerRef.Name)
}

// nativeID keys a node. Cluster volume keys carry the member enrollment ID,
// so same-named local volumes on different members are distinct nodes.
// Instance keys stay project-wide.
func nativeID(key manifest.Identity) resource.ID {
	id := string(key.Kind) + "/" + key.Project + "/" + key.Pool + "/" + key.Name
	if key.Member != "" {
		id += "@" + key.Member
	}
	return id
}

func observation(key manifest.Identity) observer.Key {
	kind := observer.InstanceType
	if key.Kind == manifest.StorageVolumeKind {
		kind = observer.VolumeType
	}
	return observer.Key{Scope: observer.Scope{Kind: kind, Project: key.Project, Pool: key.Pool, Member: key.Member}, Name: key.Name}
}

// dependencyID maps a native requirement back to the node that declares it.
// Volume requirements keep their member; instance nodes are project-wide.
func dependencyID(dependency observer.Key) (resource.ID, bool) {
	key := manifest.Identity{Project: dependency.Project, Pool: dependency.Pool, Name: dependency.Name}
	switch dependency.Kind {
	case observer.InstanceType:
		key.Kind = manifest.InstanceKind
	case observer.VolumeType:
		key.Kind, key.Member = manifest.StorageVolumeKind, dependency.Member
	default:
		return "", false
	}
	return nativeID(key), true
}

// compileGraph compiles a standalone snapshot, which must not carry placement.
// logLevel is the declared log level of the management roles.
func (g *graph) logLevel() string {
	if g == nil || g.incusOps == nil {
		return ""
	}
	return g.incusOps.Spec.LogLevel
}

func compileGraph(set manifest.Set, project string, pools []string, launch reconcile.LaunchConfig) (*graph, error) {
	return compileMemberGraph(set, project, pools, launch, nil)
}

// compileMemberGraph keys the graph by member when members are enrolled.
// Every instance and volume then needs placement on an enrolled member and
// there is no default member; without enrollment placement is rejected.
func compileMemberGraph(set manifest.Set, project string, pools []string, launch reconcile.LaunchConfig, members []manifest.MemberEnrollment) (*graph, error) {
	var placed *clusterPlacement
	if len(members) == 0 {
		for _, instance := range set.Instances {
			if instance.Spec.Placement != nil {
				return nil, errSnapshotScope
			}
		}
		for _, volume := range set.StorageVolumes {
			if volume.Spec.Placement != nil {
				return nil, errSnapshotScope
			}
		}
	} else {
		var err error
		if placed, err = resolveClusterPlacement(set, members); err != nil {
			return nil, errors.Join(errSnapshotScope, err)
		}
	}
	g := &graph{nodes: make(map[resource.ID]node), routes: make(map[eventKey][]resource.ID), launch: launch,
		pools: make(map[string]manifest.StoragePool), networks: set.NetworkIndex(), project: set.Project, incusOps: set.IncusOps,
		protected: material.BuildProtectedIndex(set), dopplerProviders: set.DopplerSources(), members: members}
	if g.project != nil && g.project.Metadata.Name != project {
		return nil, errSnapshotScope
	}
	compiledConfigs, err := set.CompileInstanceConfigurations()
	if err != nil {
		return nil, err
	}
	g.dns, err = set.DNSGrants(project)
	if err != nil {
		return nil, err
	}
	g.certificates = make(map[string]manifest.Certificate, len(set.Certificates))
	for _, cert := range set.Certificates {
		g.certificates[cert.Metadata.Name] = cert
	}
	g.dnsPlans = make(map[string]dnsPlan, len(set.DNSProviders))
	for _, provider := range set.DNSProviders {
		g.dnsPlans[provider.Metadata.Name] = dnsPlan{config: provider.Spec}
	}
	for _, instance := range set.Instances {
		for _, request := range instance.Spec.DNS {
			name := request.ProviderRef.Name
			plan := g.dnsPlans[name]
			plan.publications = append(plan.publications, instancedns.Publication{
				Hostname: request.Hostname, Project: instance.Metadata.Project, Instance: instance.Metadata.Name,
			})
			g.dnsPlans[name] = plan
		}
	}
	projects := []string{project}
	for _, instance := range set.Instances {
		if !slices.Contains(projects, instance.Metadata.Project) {
			projects = append(projects, instance.Metadata.Project)
		}
	}
	for name, plan := range g.dnsPlans {
		plan.projects = projects
		for other, published := range g.dnsPlans {
			if other == name {
				continue
			}
			for _, publication := range published.publications {
				plan.elsewhere = append(plan.elsewhere, publication.Hostname)
			}
		}
		g.dnsPlans[name] = plan
	}
	g.registries, err = set.RegistryGrants()
	if err != nil {
		return nil, err
	}
	for _, pool := range set.StoragePools {
		if !slices.Contains(pools, pool.Metadata.Name) {
			return nil, errSnapshotScope
		}
		g.pools[pool.Metadata.Name] = pool
	}

	for name, network := range g.networks {
		if network.Spec.Project != "default" && network.Spec.Project != project {
			return nil, errSnapshotScope
		}
		id := networkID(name)
		if ref := network.Spec.UplinkRef; ref != nil {
			g.route(eventKey{statusType, networkID(ref.Name)}, id)
		}
		g.routeObservation(observer.Key{Scope: observer.Scope{Kind: observer.NetworkType, Project: project}, Name: name}, id)
	}
	if len(set.ScrapeTargets) != 0 && (set.IncusOps == nil || len(set.IncusOps.Spec.ScrapeConsumers) == 0) {
		return nil, errManagementStorage
	}
	for _, target := range set.ScrapeTargets {
		if target.Metadata.Project != project {
			return nil, errSnapshotScope
		}
	}
	g.scrapeTargets = set.ScrapeTargets
	if set.IncusOps != nil && len(set.IncusOps.Spec.ScrapeConsumers) != 0 && !launch.Enabled() {
		return nil, errManagementStorage
	}
	if set.IncusOps != nil && set.IncusOps.Spec.StatusConsumer != nil {
		if !launch.Enabled() || set.ValidateStatusConsumer(set.IncusOps.Spec.StatusConsumer.Name) != nil {
			return nil, errManagementStorage
		}
	}
	for _, instance := range set.Instances {
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: instance.Metadata.Project, Name: instance.Metadata.Name}
		n := node{key: key, instance: &instance}
		if placed != nil {
			n.member = placed.instances[key]
		}
		if image, ok := instance.Spec.ImportImage(); ok {
			if source := image.Source.OCI; source != nil {
				native := *source
				native.PullAuth = nil
				instance.Spec.Incus.Source = native.NativePublicSource()
				if source.PullAuth != nil {
					instance.Spec.RegistryTarget = &policy.RegistryTarget{
						Project: key.Project, Image: key.Name, Secret: source.PullAuth.Username.Provider,
						Registry: source.Registry, Repository: source.Repository, Digest: source.Digest,
					}
				}
			} else if image.Source.Disk != nil {
				n.diskImage = &image
			}
		}
		if cfg, exists := compiledConfigs[key]; exists {
			cfgCopy := cfg
			n.config = &cfgCopy
			if len(cfgCopy.StaticEnv) > 0 {
				envCfg := make(map[string]string)
				if instance.Spec.Incus.Config != nil {
					maps.Copy(envCfg, *instance.Spec.Incus.Config)
				}
				for envName, envVal := range cfgCopy.StaticEnv {
					envCfg["environment."+envName] = envVal
				}
				instance.Spec.Incus.Config = &envCfg
			}
			if cfgCopy.Binding != nil {
				n.binding, n.bound = cfgCopy.Binding, true
			}
		}
		if err := n.selectFiles(pools); err != nil {
			return nil, err
		}
		if err := n.references(instance.Spec.DependsOn, project, pools, placed); err != nil {
			return nil, err
		}
		profiles := []string{"default"}
		if instance.Spec.Incus.Profiles != nil {
			profiles = *instance.Spec.Incus.Profiles
		}
		for _, profile := range profiles {
			n.addRequirement(observer.Key{Scope: observer.Scope{Kind: observer.ProfileType, Project: project}, Name: profile})
		}
		if instance.Spec.Incus.Devices != nil {
			for _, device := range *instance.Spec.Incus.Devices {
				if !slices.Contains(pools, device["pool"]) {
					return nil, errSnapshotScope
				}
				if !slices.Contains(n.pools, device["pool"]) {
					n.pools = append(n.pools, device["pool"])
				}
				if device["source"] != "" {
					if g.protectedVolume(device["pool"], device["source"]) {
						return nil, errManagementStorage
					}
					// A mount resolves on the instance's own member only.
					n.requireVolume(project, device["pool"], device["source"])
				}
			}
		}
		if ref := instance.Spec.NetworkRef; ref != nil {
			network := g.networks[ref.Name]
			if network.Metadata.Name == "" {
				return nil, errSnapshotScope
			}
			instance.Spec.Incus = instance.Spec.WithNetwork()
			g.route(eventKey{statusType, networkID(ref.Name)}, nativeID(key))
			g.routeObservation(observer.Key{Scope: observer.Scope{Kind: observer.NetworkType, Project: project}, Name: ref.Name}, nativeID(key))
		}
		if set.IncusOps != nil && set.IncusOps.Spec.MetricsConsumer != nil &&
			key.Name == set.IncusOps.Spec.MetricsConsumer.Name {
			if !launch.Enabled() {
				return nil, errManagementStorage
			}
			devices := make(map[string]map[string]string)
			if instance.Spec.Incus.Devices != nil {
				maps.Copy(devices, *instance.Spec.Incus.Devices)
			}
			volume := manifest.IncusMetricsVolume(key.Name)
			devices["ops-incus-metrics"] = map[string]string{
				"type": "disk", "pool": launch.Pool, "source": volume,
				"path": manifest.IncusMetricsMount, "readonly": "true",
			}
			instance.Spec.Incus.Devices = &devices
			if !slices.Contains(n.pools, launch.Pool) {
				n.pools = append(n.pools, launch.Pool)
			}
			n.requireVolume(project, launch.Pool, volume)
		}
		if set.IncusOps != nil && set.IncusOps.Spec.AuthorizesScrapeConsumer(key.Name) {
			devices := make(map[string]map[string]string)
			if instance.Spec.Incus.Devices != nil {
				maps.Copy(devices, *instance.Spec.Incus.Devices)
			}
			volume := manifest.ScrapeDiscoveryVolume(key.Name)
			devices["ops-scrape-discovery"] = map[string]string{
				"type": "disk", "pool": launch.Pool, "source": volume,
				"path": manifest.ScrapeDiscoveryMount, "readonly": "true", "required": "true",
			}
			instance.Spec.Incus.Devices = &devices
			if !slices.Contains(n.pools, launch.Pool) {
				n.pools = append(n.pools, launch.Pool)
			}
			n.requireVolume(project, launch.Pool, volume)
		}
		if set.IncusOps != nil && set.IncusOps.Spec.StatusConsumer != nil &&
			key.Name == set.IncusOps.Spec.StatusConsumer.Name {
			devices := make(map[string]map[string]string)
			if instance.Spec.Incus.Devices != nil {
				maps.Copy(devices, *instance.Spec.Incus.Devices)
			}
			devices[manifest.DeploymentStatusDevice] = map[string]string{
				"type": "disk", "pool": launch.Pool, "source": manifest.HandoffVolume + "/" + deploymentstatus.Directory,
				"path": manifest.DeploymentStatusMount, "readonly": "true", "required": "true",
			}
			instance.Spec.Incus.Devices = &devices
			if !slices.Contains(n.pools, launch.Pool) {
				n.pools = append(n.pools, launch.Pool)
			}
			n.requireVolume(project, launch.Pool, manifest.HandoffVolume)
		}
		if err := g.addNode(n, project); err != nil {
			return nil, err
		}
	}
	for _, volume := range set.StorageVolumes {
		key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: volume.Metadata.Project,
			Pool: volume.Spec.Pool, Name: volume.Metadata.Name}
		var member manifest.MemberEnrollment
		if placed != nil {
			// Local volume identity is (project, member enrollment, pool, name).
			member = placed.volumeMember(volume)
			key.Member = member.ID.String()
		}
		if !slices.Contains(pools, key.Pool) {
			return nil, errSnapshotScope
		}
		if g.protectedVolume(key.Pool, key.Name) {
			return nil, errManagementStorage
		}
		n := node{key: key, volume: &volume, pools: []string{key.Pool}, member: member}
		if err := n.references(volume.Spec.DependsOn, project, pools, placed); err != nil {
			return nil, err
		}
		if err := g.addNode(n, project); err != nil {
			return nil, err
		}
	}

	return g, nil
}

// references adds typed dependencies. In cluster mode they come from the
// resolved placement: a volume dependency resolves on the node's member
// unless the reference names another one, and an instance dependency is
// observed on the member that instance is placed on.
func (n *node) references(refs []manifest.Reference, project string, pools []string, placed *clusterPlacement) error {
	for _, ref := range refs {
		if ref.Project != "" && ref.Project != project {
			return errSnapshotScope
		}

		key := manifest.Identity{Kind: ref.Kind, Project: project, Pool: ref.Pool, Name: ref.Name}
		if !key.IsNativeResource() || (ref.Kind == manifest.StorageVolumeKind && !slices.Contains(pools, ref.Pool)) {
			return errSnapshotScope
		}
		if placed == nil {
			n.addRequirement(observation(key))
		}
	}
	if placed != nil {
		for _, dependency := range placed.dependencies[n.key] {
			n.addRequirement(placed.observation(dependency))
		}
	}
	return nil
}

func (n *node) addRequirement(dep observer.Key) {
	if !slices.Contains(n.requires, dep) {
		n.requires = append(n.requires, dep)
	}
}

func (g *graph) protectedVolume(pool, source string) bool {
	name, _, _ := strings.Cut(source, "/")
	return manifest.ManagementName(name) || (pool == g.launch.Pool && name != "" &&
		(name == g.launch.Wrapper || name == g.launch.Contracts || name == g.launch.Sockets))
}

func (g *graph) protectedProfile(profile *observer.ProfileSpec) bool {
	if manifest.ManagementName(profile.Name) {
		return true
	}
	for _, disk := range profile.StorageMounts {
		if g.protectedVolume(disk.Pool, disk.Source) {
			return true
		}
	}
	return false
}

func (g *graph) addNode(n node, project string) error {
	if n.key.Project != project || !n.key.IsNativeResource() || manifest.ManagementName(n.key.Name) {
		return errSnapshotScope
	}
	id := nativeID(n.key)
	if _, exists := g.nodes[id]; exists {
		return errSnapshotScope
	}
	g.nodes[id] = n
	g.routeObservation(n.observation(), id)
	g.routeRequirements(n, id)
	for _, name := range n.pools {
		if _, exists := g.pools[name]; exists {
			g.route(eventKey{statusType, poolID(name)}, id)
		}
	}
	return nil
}

func (g *graph) routeRequirements(n node, id resource.ID) {
	for _, dependency := range n.requires {
		g.routeObservation(dependency, id)
		if dependencyID, native := dependencyID(dependency); native {
			g.route(eventKey{statusType, dependencyID}, id)
		}
	}
}

func (g *graph) bindingTargets() []manifest.Identity {
	var targets []manifest.Identity
	for _, n := range g.nodes {
		if n.binding != nil {
			targets = append(targets, n.key)
		}
	}
	return targets
}

func (g *graph) routeObservation(key observer.Key, id resource.ID) {
	g.route(eventKey{key.Kind, key.Pointer().ID()}, id)
	g.route(eventKey{observer.CoverageType, key.Scope.CoveragePointer().ID()}, id)
}

func (g *graph) route(event eventKey, id resource.ID) {
	if !slices.Contains(g.routes[event], id) {
		g.routes[event] = append(g.routes[event], id)
	}
}

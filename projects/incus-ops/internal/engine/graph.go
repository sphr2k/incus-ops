package engine

import (
	"maps"
	"slices"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/instancedns"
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
}

func (g *graph) managementPending() bool {
	return g.incusOps != nil && !g.handedOff
}

func (g *graph) managementRole(key manifest.Identity) bool {
	return g.incusOps != nil && key.Kind == manifest.InstanceKind && key.Project == g.incusOps.Metadata.Project &&
		(key.Name == g.incusOps.Spec.ReconcilerRef.Name || key.Name == g.incusOps.Spec.BrokerRef.Name)
}

func nativeID(key manifest.Identity) resource.ID {
	return string(key.Kind) + "/" + key.Project + "/" + key.Pool + "/" + key.Name
}

func observation(key manifest.Identity) observer.Key {
	kind := observer.InstanceType
	if key.Kind == manifest.StorageVolumeKind {
		kind = observer.VolumeType
	}
	return observer.Key{Scope: observer.Scope{Kind: kind, Project: key.Project, Pool: key.Pool}, Name: key.Name}
}

func compileGraph(set manifest.Set, project string, pools []string, launch reconcile.LaunchConfig) (*graph, error) {
	// This graph still keys native resources without an enrolled member.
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
	g := &graph{nodes: make(map[resource.ID]node), routes: make(map[eventKey][]resource.ID), launch: launch,
		pools: make(map[string]manifest.StoragePool), networks: set.NetworkIndex(), project: set.Project, incusOps: set.IncusOps,
		protected: material.BuildProtectedIndex(set), dopplerProviders: set.DopplerSources()}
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
		if err := n.references(instance.Spec.DependsOn, project, pools); err != nil {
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
					n.addRequirement(observer.Key{Scope: observer.Scope{
						Kind: observer.VolumeType, Project: project, Pool: device["pool"],
					}, Name: device["source"]})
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
			n.addRequirement(observer.Key{Scope: observer.Scope{
				Kind: observer.VolumeType, Project: project, Pool: launch.Pool,
			}, Name: volume})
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
			n.addRequirement(observer.Key{Scope: observer.Scope{
				Kind: observer.VolumeType, Project: project, Pool: launch.Pool,
			}, Name: volume})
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
			n.addRequirement(observer.Key{Scope: observer.Scope{
				Kind: observer.VolumeType, Project: project, Pool: launch.Pool,
			}, Name: manifest.HandoffVolume})
		}
		if err := g.addNode(n, project); err != nil {
			return nil, err
		}
	}
	for _, volume := range set.StorageVolumes {
		key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: volume.Metadata.Project,
			Pool: volume.Spec.Pool, Name: volume.Metadata.Name}
		if !slices.Contains(pools, key.Pool) {
			return nil, errSnapshotScope
		}
		if g.protectedVolume(key.Pool, key.Name) {
			return nil, errManagementStorage
		}
		n := node{key: key, volume: &volume, pools: []string{key.Pool}}
		if err := n.references(volume.Spec.DependsOn, project, pools); err != nil {
			return nil, err
		}
		if err := g.addNode(n, project); err != nil {
			return nil, err
		}
	}

	return g, nil
}

func (n *node) references(refs []manifest.Reference, project string, pools []string) error {
	for _, ref := range refs {
		if ref.Project != "" && ref.Project != project {
			return errSnapshotScope
		}

		key := manifest.Identity{Kind: ref.Kind, Project: project, Pool: ref.Pool, Name: ref.Name}
		if !key.IsNativeResource() || (ref.Kind == manifest.StorageVolumeKind && !slices.Contains(pools, ref.Pool)) {
			return errSnapshotScope
		}
		n.addRequirement(observation(key))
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
	g.routeObservation(observation(n.key), id)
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
		var kind manifest.Kind
		switch dependency.Kind {
		case observer.InstanceType:
			kind = manifest.InstanceKind
		case observer.VolumeType:
			kind = manifest.StorageVolumeKind
		}
		if kind != "" {
			dependencyID := nativeID(manifest.Identity{Kind: kind, Project: dependency.Project, Pool: dependency.Pool, Name: dependency.Name})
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

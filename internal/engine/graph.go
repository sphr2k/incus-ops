package engine

import (
	"slices"

	"github.com/cosi-project/runtime/pkg/resource"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
)

type node struct {
	key      manifest.Identity
	instance *manifest.Instance
	volume   *manifest.StorageVolume
	binding  *manifest.SecretBinding
	requires []observer.Key
	bound    bool
}

type eventKey struct {
	kind resource.Type
	id   resource.ID
}

type graph struct {
	nodes  map[resource.ID]node
	routes map[eventKey][]resource.ID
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

func compileGraph(set manifest.Set, project string, pools []string) (*graph, error) {
	g := &graph{nodes: make(map[resource.ID]node), routes: make(map[eventKey][]resource.ID)}
	for _, instance := range set.Instances {
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: instance.Metadata.Project, Name: instance.Metadata.Name}
		n := node{key: key, instance: &instance}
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
				if device["source"] != "" {
					n.addRequirement(observer.Key{Scope: observer.Scope{
						Kind: observer.VolumeType, Project: project, Pool: device["pool"],
					}, Name: device["source"]})
				}
			}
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
		n := node{key: key, volume: &volume}
		if err := n.references(volume.Spec.DependsOn, project, pools); err != nil {
			return nil, err
		}
		if err := g.addNode(n, project); err != nil {
			return nil, err
		}
	}
	for _, binding := range set.SecretBindings {
		if binding.Metadata.Project != project {
			return nil, errSnapshotScope
		}
		ref := binding.Spec.InstanceRef
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: project, Name: ref.Name}
		id := nativeID(key)
		n, ok := g.nodes[id]
		if !ok || (ref.Project != "" && ref.Project != project) {
			return nil, errSnapshotScope
		}
		n.bound = true
		n.binding = &binding
		if err := n.references(binding.Spec.DependsOn, project, pools); err != nil {
			return nil, err
		}
		g.nodes[id] = n
		g.routeRequirements(n, id)
	}
	return g, nil
}

func (n *node) references(refs []manifest.Reference, project string, pools []string) error {
	for _, ref := range refs {
		if ref.Project != "" && ref.Project != project {
			return errSnapshotScope
		}
		if ref.Kind == manifest.SecretBindingKind {
			n.bound = true
			continue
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

func (g *graph) addNode(n node, project string) error {
	if n.key.Project != project || !n.key.IsNativeResource() {
		return errSnapshotScope
	}
	id := nativeID(n.key)
	if _, exists := g.nodes[id]; exists {
		return errSnapshotScope
	}
	g.nodes[id] = n
	g.routeObservation(observation(n.key), id)
	g.routeRequirements(n, id)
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

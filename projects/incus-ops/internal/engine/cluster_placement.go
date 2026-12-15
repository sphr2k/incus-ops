package engine

import (
	"errors"
	"github.com/google/uuid"
	"maps"
	"slices"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
)

var errClusterDispatcherUnavailable = errors.New("multi-member placement requires a member-aware reconcile dispatcher")

// clusterPlacement resolves the native graph's placement edges without
// giving the legacy dispatcher authority to write cluster resources.
type clusterPlacement struct {
	members      map[string]manifest.MemberEnrollment
	instances    map[manifest.Identity]manifest.MemberEnrollment
	volumes      map[manifest.Identity]manifest.MemberEnrollment
	mounts       map[manifest.Identity]map[string]manifest.Identity
	dependencies map[manifest.Identity][]manifest.Identity
}

// volumeMember returns the enrollment of a volume that resolve accepted.
func (g *clusterPlacement) volumeMember(volume manifest.StorageVolume) manifest.MemberEnrollment {
	return g.members[volume.Spec.Placement.Member]
}

// observation scopes a resolved dependency to the inventory of the member it
// is placed on. Volume keys already carry their enrollment ID.
func (g *clusterPlacement) observation(dependency manifest.Identity) observer.Key {
	key := observation(dependency)
	if dependency.Kind == manifest.InstanceKind {
		key.Member = g.instances[dependency].ID.String()
	}
	return key
}

func resolveClusterPlacement(set manifest.Set, members []manifest.MemberEnrollment) (*clusterPlacement, error) {
	index, err := manifest.NewEnrollmentIndex(members)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]manifest.MemberEnrollment, len(members))
	for _, member := range members {
		byName[member.Name] = member
	}
	g := &clusterPlacement{members: byName, instances: make(map[manifest.Identity]manifest.MemberEnrollment), volumes: make(map[manifest.Identity]manifest.MemberEnrollment), mounts: make(map[manifest.Identity]map[string]manifest.Identity)}
	for _, volume := range set.StorageVolumes {
		if volume.Spec.Placement == nil {
			return nil, errSnapshotScope
		}
		member := byName[volume.Spec.Placement.Member]
		key, err := index.LocalVolumeKey(manifest.Identity{Kind: manifest.StorageVolumeKind, Project: volume.Metadata.Project, Pool: volume.Spec.Pool, Name: volume.Metadata.Name, Member: member.Name})
		if err != nil || g.volumes[key].ID != uuid.Nil {
			return nil, errSnapshotScope
		}
		g.volumes[key] = member
	}
	for _, instance := range set.Instances {
		if instance.Spec.Placement == nil {
			return nil, errSnapshotScope
		}
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: instance.Metadata.Project, Name: instance.Metadata.Name}
		member := byName[instance.Spec.Placement.Member]
		if !key.IsNativeResource() || member.ID == uuid.Nil || g.instances[key].ID != uuid.Nil {
			return nil, errSnapshotScope
		}
		g.instances[key] = member
		if instance.Spec.Incus.Devices == nil {
			continue
		}
		for name, device := range *instance.Spec.Incus.Devices {
			if device["type"] != "disk" || device["source"] == "" {
				continue
			}
			volume, err := index.LocalVolumeKey(manifest.Identity{Kind: manifest.StorageVolumeKind, Project: key.Project, Pool: device["pool"], Name: device["source"], Member: member.Name})
			if err != nil || g.volumes[volume].ID == uuid.Nil {
				return nil, errSnapshotScope
			}
			if g.mounts[key] == nil {
				g.mounts[key] = make(map[string]manifest.Identity)
			}
			g.mounts[key][name] = volume
		}
	}
	g.dependencies = make(map[manifest.Identity][]manifest.Identity)
	resolve := func(key manifest.Identity, member string, refs []manifest.Reference) error {
		for _, ref := range refs {
			project := ref.Project
			if project == "" {
				project = key.Project
			}
			dep := manifest.Identity{Kind: ref.Kind, Project: project, Pool: ref.Pool, Name: ref.Name, Member: ref.Member}
			switch ref.Kind {
			case manifest.InstanceKind:
				if g.instances[dep].ID == uuid.Nil {
					return errSnapshotScope
				}
			case manifest.StorageVolumeKind:
				if dep.Member == "" {
					dep.Member = member
				}
				local, err := index.LocalVolumeKey(dep)
				if err != nil || g.volumes[local].ID == uuid.Nil {
					return errSnapshotScope
				}
				dep = local
			default:
				return errSnapshotScope
			}
			g.dependencies[key] = append(g.dependencies[key], dep)
		}
		return nil
	}
	for _, instance := range set.Instances {
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: instance.Metadata.Project, Name: instance.Metadata.Name}
		if err := resolve(key, instance.Spec.Placement.Member, instance.Spec.DependsOn); err != nil {
			return nil, err
		}
		for _, name := range slices.Sorted(maps.Keys(g.mounts[key])) {
			volume := g.mounts[key][name]
			if !slices.Contains(g.dependencies[key], volume) {
				g.dependencies[key] = append(g.dependencies[key], volume)
			}
		}
	}
	for _, volume := range set.StorageVolumes {
		key, err := index.LocalVolumeKey(manifest.Identity{Kind: manifest.StorageVolumeKind, Project: volume.Metadata.Project, Pool: volume.Spec.Pool, Name: volume.Metadata.Name, Member: volume.Spec.Placement.Member})
		if err != nil {
			return nil, err
		}
		if err := resolve(key, volume.Spec.Placement.Member, volume.Spec.DependsOn); err != nil {
			return nil, err
		}
	}
	return g, nil
}

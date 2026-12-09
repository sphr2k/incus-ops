package engine

import (
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// clusterPlacement resolves the native graph's placement edges without
// giving the legacy dispatcher authority to write cluster resources.
type clusterPlacement struct {
	instances map[manifest.Identity]manifest.MemberEnrollment
	volumes   map[manifest.Identity]manifest.MemberEnrollment
	mounts    map[manifest.Identity]map[string]manifest.Identity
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
	g := &clusterPlacement{instances: make(map[manifest.Identity]manifest.MemberEnrollment), volumes: make(map[manifest.Identity]manifest.MemberEnrollment), mounts: make(map[manifest.Identity]map[string]manifest.Identity)}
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
	return g, nil
}

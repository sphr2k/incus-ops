package engine

import (
	"context"
	"net/http"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
)

type orphanInventory interface {
	GetInstance(context.Context, string) (*api.Instance, string, error)
	ProveProjectInstanceIdentityAbsent(context.Context, string, string, string) bool
	GetCustomVolume(context.Context, string, string) (*api.StorageVolume, string, error)
	NoActiveProjectOperations(context.Context) bool
}

type orphanEvidence struct {
	ctx     context.Context
	native  orphanInventory
	project string
	source  sourceSpec
}

// absent proves an old, undesired Instance or StorageVolume cannot take part
// in the current deployment.
func (e *orphanEvidence) absent(entry journal.Entry) bool {
	if !e.retired(entry) || !e.native.NoActiveProjectOperations(e.ctx) {
		return false
	}
	// A successful inventory can still be authorization-filtered. Require
	// Incus's direct 404 after checking for active operations.
	switch entry.Key.Kind {
	case manifest.InstanceKind:
		return e.native.ProveProjectInstanceIdentityAbsent(e.ctx, entry.Key.Name, entry.Applied.NativeUUID, entry.Applied.Marker.Resource.String())
	case manifest.StorageVolumeKind:
		volume, _, err := e.native.GetCustomVolume(e.ctx, entry.Key.Pool, entry.Key.Name)
		return volume == nil && api.StatusErrorCheck(err, http.StatusNotFound)
	default:
		return false
	}
}

func (e *orphanEvidence) retired(entry journal.Entry) bool {
	if !e.source.mayRetire(entry.Key) || entry.Key.Project != e.project || !entry.Key.IsNativeResource() ||
		e.source.graph == nil || e.referenced(entry.Key) {
		return false
	}
	if entry.Key.Kind != manifest.InstanceKind && entry.Key.Kind != manifest.StorageVolumeKind {
		return false
	}
	if entry.Key.Kind == manifest.StorageVolumeKind && entry.Key.Pool == "" {
		return false
	}
	return entry.Applied != nil && e.previous(entry.Applied.Revision)
}

func (e *orphanEvidence) referenced(key manifest.Identity) bool {
	if key.Kind == manifest.StorageVolumeKind {
		return e.activeVolume(key)
	}
	return e.activeInstance(key)
}

func (e *orphanEvidence) previous(rev journal.Revision) bool {
	return rev.Generation > 0 && rev.Generation < e.source.Revision.Generation && rev.Commit != e.source.Revision.Commit
}

func (e *orphanEvidence) activeInstance(key manifest.Identity) bool {
	g := e.source.graph
	if _, exists := g.nodes[nativeID(key)]; exists || g.managementRole(key) || manifest.ManagementName(key.Name) {
		return true
	}
	for _, node := range g.nodes {
		for _, dependency := range node.requires {
			if dependency.Kind == observer.InstanceType && dependency.Project == key.Project && dependency.Name == key.Name {
				return true
			}
		}
	}
	return false
}

// orphanAbsent proves a record absent with evidence from its own member in
// cluster mode. Another member's 404 or idle operation list proves nothing,
// and neither does a member that cannot be reached.
func (p *statusPublisher) orphanAbsent(ctx context.Context, evidence *orphanEvidence, entry journal.Entry) bool {
	if p.queue == nil || !p.queue.clustered() {
		return evidence.absent(entry)
	}
	native, err := p.queue.writerOn(ctx, entryMember(entry))
	if err != nil {
		return false
	}
	scoped := orphanEvidence{ctx: evidence.ctx, native: native, project: evidence.project, source: evidence.source}
	return scoped.absent(entry)
}

func (e *orphanEvidence) activeVolume(key manifest.Identity) bool {
	g := e.source.graph
	if _, exists := g.nodes[nativeID(key)]; exists || g.protectedVolume(key.Pool, key.Name) {
		return true
	}
	for _, node := range g.nodes {
		for _, dependency := range node.requires {
			// A volume on another member is a different volume.
			if dependency.Kind == observer.VolumeType && dependency.Project == key.Project &&
				dependency.Pool == key.Pool && dependency.Name == key.Name &&
				(dependency.Member == "" || key.Member == "" || dependency.Member == key.Member) {
				return true
			}
		}
	}
	return false
}

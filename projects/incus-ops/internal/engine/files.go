package engine

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

type desiredFile struct {
	target  string
	content string
	// live: the file's outer projection is declared Live.
	live bool
}

func (q *workQueue) withFiles(ctx context.Context, n node, rev journal.Revision, admission admission) (node, error) {
	if len(n.files) == 0 {
		return n, nil
	}
	// Projections live in a local pool of the instance's own member.
	native, err := q.writerOn(ctx, n.memberID())
	if q.clustered() && err != nil {
		return n, err
	}
	if native == nil {
		return n, incusapi.ErrFileProjection
	}
	instance := *n.instance
	devices := maps.Clone(*instance.Spec.Incus.Devices)
	for _, file := range n.files {
		if err := q.authorize(ctx, n.key, rev, admission); err != nil {
			return n, err
		}
		content := []byte(file.content)
		source, err := native.StageFileProjection(ctx, n.filePool, q.controller, string(journal.Hash(content)), content)
		if err != nil {
			return n, incusapi.ErrFileProjection
		}
		projectFileDevice(devices, n.filePool, file.target, source)
	}
	instance.Spec.Incus.Devices = &devices
	n.instance = &instance
	return n, nil
}

func (p *statusPublisher) readOnlyFileDevices(n node) node {
	if len(n.files) == 0 {
		return n
	}
	instance := *n.instance
	devices := maps.Clone(*instance.Spec.Incus.Devices)
	for _, file := range n.files {
		source := incusapi.FileProjectionPath(p.binding.Controller, string(journal.Hash([]byte(file.content))))
		projectFileDevice(devices, n.filePool, file.target, source)
	}
	instance.Spec.Incus.Devices = &devices
	n.instance = &instance
	return n
}

func fileDeviceName(target string) string {
	return "ops-file-" + string(journal.Hash([]byte(target)))[:24]
}

// liveFileDevices names the projected devices of static files declared Live.
// They are read-only mounts, so the applier blocks instead of restarting when
// one of them changes on a running instance.
func (n node) liveFileDevices() []string {
	var devices []string
	for _, file := range n.files {
		if file.live {
			devices = append(devices, fileDeviceName(file.target))
		}
	}
	return devices
}

func projectFileDevice(devices map[string]map[string]string, pool, target, source string) {
	devices[fileDeviceName(target)] = map[string]string{
		"type": "disk", "pool": pool, "source": source, "path": target, "readonly": "true", "required": "true",
	}
}

func (n *node) selectFiles(pools []string) error {
	if n.config == nil || len(n.config.StaticFiles) == 0 {
		return nil
	}
	for _, sf := range n.config.StaticFiles {
		live := sf.Activation == policy.ActivationLive
		if !sf.IsTree {
			n.files = append(n.files, desiredFile{target: sf.Target, content: sf.Content, live: live})
			continue
		}
		for _, rel := range slices.Sorted(maps.Keys(sf.Files)) {
			n.files = append(n.files, desiredFile{target: sf.Target + "/" + rel, content: sf.Files[rel], live: live})
		}
	}
	if len(n.files) == 0 {
		return nil
	}
	if n.instance.Spec.Incus.Devices == nil {
		return errSnapshotScope
	}
	for _, device := range *n.instance.Spec.Incus.Devices {
		if device["type"] == "disk" && device["path"] == "/" && slices.Contains(pools, device["pool"]) {
			n.filePool = device["pool"]
			return nil
		}
	}
	return errSnapshotScope
}

const fileProjectionGC = "FileProjections///collect"

type fileCollectionStatus struct {
	Revision journal.Revision
	deploymentstatus.VolumeMaintenance
}

func (q *workQueue) collectFiles(ctx context.Context, active sourceSpec) (fileCollectionStatus, error) {
	result := fileCollectionStatus{Revision: active.Revision}
	if !q.apply || q.native == nil {
		result.Reason = "apply_paused"
		return result, nil
	}
	if q.clustered() {
		// Projections are member-local. Collection still proves complete
		// inventory with member-less scopes that no cluster observer fills,
		// so it stays off until it collects per member.
		result.Reason = "member_collection_unavailable"
		return result, nil
	}
	if !active.Fresh || active.graph.inclusion.Partial() {
		result.Reason = "source_unverified"
		return result, nil
	}
	if active.graph.managementPending() {
		result.Reason = "management_handoff_unavailable"
		return result, nil
	}
	// Removal is exclusive to every pass that may mount a projection.
	// Taking the lock only here keeps a collection with nothing to do
	// from queueing behind a slow pass and stalling all later passes.
	q.fileOperations.Lock()
	defer q.fileOperations.Unlock()
	if !q.native.NoActiveProjectOperations(ctx) {
		result.Reason = "native_operations_unverified"
		return result, reconcile.ErrRead
	}
	keep := make(map[string]map[string]bool)
	protect := func(pool, name string) {
		if keep[pool] == nil {
			keep[pool] = make(map[string]bool)
		}
		keep[pool][name] = true
	}
	for _, node := range active.graph.nodes {
		if node.key.Kind == manifest.StorageVolumeKind {
			protect(node.key.Pool, node.key.Name)
		}
		for _, dependency := range node.requires {
			if dependency.Kind == observer.VolumeType {
				protect(dependency.Pool, dependency.Name)
			}
		}
		for _, file := range node.files {
			digest := string(journal.Hash([]byte(file.content)))
			protect(node.filePool, strings.TrimSuffix(incusapi.FileProjectionPath(q.controller, digest), "/content"))
		}
	}
	for _, pool := range q.filePools {
		scope := observer.Scope{Kind: observer.VolumeType, Project: q.project, Pool: pool}
		if !q.covered(ctx, scope) {
			result.Reason = "inventory_incomplete"
			return result, reconcile.ErrRead
		}
	}
	result.Reason = "collection_complete"
	for _, pool := range q.filePools {
		scope := observer.Scope{Kind: observer.VolumeType, Project: q.project, Pool: pool}
		fence := func(remove func() error) error {
			return q.store.WithActiveRevision(ctx, active.Revision, func() error {
				current, err := readSource(ctx, q.st)
				if err != nil || !current.Fresh || current.Revision != active.Revision ||
					current.graph == nil || current.graph.inclusion.Partial() || current.graph.managementPending() || !q.covered(ctx, scope) {
					return journal.ErrStale
				}
				return remove()
			})
		}
		counts, err := q.native.CollectFileProjections(ctx, pool, q.controller, keep[pool], fence)
		result.Protected += counts.Protected
		result.ManagementReferenced += counts.ManagementReferenced
		result.ManagementUnreferenced += counts.ManagementUnreferenced
		result.Desired += counts.Desired
		result.Referenced += counts.Referenced
		result.Snapshots += counts.Snapshots
		result.Changed += counts.Changed
		result.Collected += counts.Collected
		if err != nil {
			result.Reason = "collection_unresolved"
			return result, err
		}
	}
	return result, nil
}

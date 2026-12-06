package engine

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/observer"
)

type desiredFile struct {
	target  string
	content string
}

func (q *workQueue) withFiles(ctx context.Context, n node, rev journal.Revision, admission admission) (node, error) {
	if len(n.files) == 0 {
		return n, nil
	}
	if q.native == nil {
		return n, incusapi.ErrFileProjection
	}
	instance := *n.instance
	devices := maps.Clone(*instance.Spec.Incus.Devices)
	for _, file := range n.files {
		if err := q.authorize(ctx, n.key, rev, admission); err != nil {
			return n, err
		}
		content := []byte(file.content)
		source, err := q.native.StageFileProjection(ctx, n.filePool, q.controller, string(journal.Hash(content)), content)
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

func projectFileDevice(devices map[string]map[string]string, pool, target, source string) {
	deviceName := "ops-file-" + string(journal.Hash([]byte(target)))[:24]
	devices[deviceName] = map[string]string{
		"type": "disk", "pool": pool, "source": source, "path": target, "readonly": "true", "required": "true",
	}
}

func (n *node) selectFiles(contents map[manifestFileKey]string, pools []string) error {
	for _, target := range slices.Sorted(maps.Keys(n.instance.Spec.Files)) {
		ref := n.instance.Spec.Files[target].FileRef
		if ref != "" {
			n.files = append(n.files, desiredFile{target: target, content: contents[manifestFileKey{n.key.Project, ref}]})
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

type manifestFileKey struct{ project, name string }

const fileProjectionGC = "FileProjections///collect"

func (q *workQueue) collectFiles(ctx context.Context, active sourceSpec) error {
	if !q.apply || !active.Fresh || q.native == nil {
		return nil
	}
	if active.graph.managementPending() {
		return nil
	}
	if err := q.checkProject(ctx, active); err != nil {
		return err
	}
	entries, err := q.store.List(ctx)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Pending != nil {
			return nil
		}
	}
	keep := make(map[string]map[string]bool)
	for _, node := range active.graph.nodes {
		if len(node.files) == 0 {
			continue
		}
		if keep[node.filePool] == nil {
			keep[node.filePool] = make(map[string]bool)
		}
		for _, file := range node.files {
			keep[node.filePool][string(journal.Hash([]byte(file.content)))] = true
		}
	}
	guard := func() error {
		current, err := readSource(ctx, q.st)
		if err != nil || !current.Fresh || current.Revision != active.Revision {
			return journal.ErrStale
		}
		return nil
	}
	for _, pool := range q.filePools {
		if !q.covered(ctx, observer.Scope{Kind: observer.VolumeType, Project: q.project, Pool: pool}) {
			continue
		}
		if err := q.native.CollectFileProjections(ctx, pool, q.controller, keep[pool], guard); err != nil {
			// A maintenance read or delete failure must not block workload
			// reconciliation. The next verified snapshot retries collection.
			q.metrics.Attempt(time.Now(), false, true)
		}
	}
	return nil
}

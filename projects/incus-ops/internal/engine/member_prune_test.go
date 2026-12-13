package engine

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func TestClusterPruneUsesPlacedIncarnationAndRetainsLocalVolumes(t *testing.T) {
	for _, scenario := range []string{"delete", "lost delete without sibling coverage", "unrestricted import", "paused", "retained policy", "stale source", "missing volume coverage", "wrong member volume key", "snapshot", "unknown backup inventory", "moved", "duplicate incarnation", "replaced enrollment"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			f := newFakeMembers(t, true)
			management := strings.NewReplacer(
				"project: test", "project: lab",
				"member: xps", "member: node-a",
				"standaloneMember: xps", "standaloneMember: node-a",
				"members: [{name: xps, pools: [local]}]", "members: [{name: node-a, pools: [local]}, {name: node-b, pools: [local], broker: {address: '192.0.2.12:7443'}}]",
				"apiVersion: "+manifest.Version+"\nkind: IncusOps", "apiVersion: "+manifest.LifecycleVersion+"\nkind: IncusOps",
				"  brokerProviders:", "  prune: true\n  brokerProviders:",
			).Replace(clusterManagementManifestYAML(strings.Repeat("a", 64)))
			app := strings.NewReplacer(
				manifest.Version, manifest.LifecycleVersion,
				"powerState: Unmanaged", "powerState: Running, deletionPolicy: Delete",
				"type: container, source:", "type: container, devices: {root: {type: disk, pool: local, path: /}, data: {type: disk, pool: local, path: /data, source: shared-data}}, source:",
			).Replace(ociInstanceDoc("app-b", "node-b"))
			policy := "Delete"
			if scenario == "retained policy" {
				policy = "Retain"
				app = strings.Replace(app, "deletionPolicy: Delete", "deletionPolicy: Retain", 1)
			}
			volumeA, volumeB := volumeDoc("shared-data", "node-a"), volumeDoc("shared-data", "node-b")
			c := newClusterQueue(t, f, nil, management, app, volumeA, volumeB)
			c.active.graph.handedOff = true
			c.publish(t)
			key := instanceKey("app-b")
			member := memberFixture()[1].ID.String()
			setup, err := reconcile.NewForMembers(c.store, func(context.Context, manifest.Identity, journal.Revision) error { return nil }, reconcile.Options{AllowPower: true})
			if err != nil {
				t.Fatal(err)
			}
			applier, err := c.queue.on(ctx, setup, member)
			if err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			for _, location := range []string{"node-a", "node-b"} {
				f.volumes[location+"/shared-data"] = &api.StorageVolume{Name: "shared-data", Location: location, Project: "lab", Type: "custom", ContentType: "filesystem"}
			}
			f.mu.Unlock()
			if err := applier.Instance(ctx, *c.active.graph.nodes[nativeID(key)].instance, c.active.Revision); err != nil {
				t.Fatal(err)
			}
			entry, err := c.store.Get(ctx, key)
			if err != nil || entry.Applied == nil || entry.Applied.DeletionPolicy != policy {
				t.Fatalf("setup did not apply %s: %+v, %v", policy, entry.Applied, err)
			}
			if scenario == "paused" {
				management = strings.Replace(management, "prune: true", "prune: false", 1)
			}
			docs := []string{management, volumeA}
			if scenario != "wrong member volume key" {
				docs = append(docs, volumeB)
			}
			rev := c.advance(t, "b", docs...)
			c.active.graph.handedOff = true
			if scenario == "stale source" {
				c.active.Fresh = false
			}
			c.publish(t)
			if scenario == "missing volume coverage" {
				scope := observer.Scope{Kind: observer.VolumeType, Project: key.Project, Pool: "local", Member: member}
				if err := c.st.Destroy(ctx, scope.CoveragePointer()); err != nil {
					t.Fatal(err)
				}
			}
			f.mu.Lock()
			switch scenario {
			case "snapshot":
				path := "/1.0/instances/" + key.Name + "/snapshots"
				f.pruneInventory = map[string]any{path: []string{path + "/keep"}}
			case "unknown backup inventory":
				f.pruneInventory = map[string]any{"/1.0/instances/" + key.Name + "/backups": nil}
			case "moved":
				f.instances[key.Name].Location = "node-a"
			case "duplicate incarnation":
				copy := *f.instances[key.Name]
				copy.Name, copy.Location = "ambiguous", "node-a"
				copy.Config = maps.Clone(copy.Config)
				f.instances[copy.Name] = &copy
			case "replaced enrollment":
				f.records["node-b"]["config"] = map[string]string{"user.incus-ops.enrollment": uuid.NewString()}
			}
			f.restrictedProject = scenario != "unrestricted import"
			f.loseDelete = scenario == "lost delete without sibling coverage"
			f.requests = nil
			f.mu.Unlock()
			handled, err := c.queue.prune(ctx, entry, rev)
			writes := f.served(func(r memberRequest) bool { return r.method == http.MethodPut || r.method == http.MethodDelete })
			if scenario == "lost delete without sibling coverage" {
				entry, readErr := c.store.Get(ctx, key)
				if !handled || err == nil || readErr != nil || entry.Pending == nil || entry.Pending.Action != journal.Delete {
					t.Fatalf("missing uncertain delete: %+v, %v, %v", entry.Pending, err, readErr)
				}
				scope := observer.Scope{Kind: observer.InstanceType, Project: key.Project, Member: memberFixture()[0].ID.String()}
				if err := c.st.Destroy(ctx, scope.CoveragePointer()); err != nil {
					t.Fatal(err)
				}
				if _, err := c.queue.prune(ctx, entry, rev); err == nil {
					t.Fatal("closed prune without sibling coverage")
				}
				entry, readErr = c.store.Get(ctx, key)
				if readErr != nil || entry.Pending == nil || entry.Applied == nil {
					t.Fatal("lost original association")
				}
				coverage := observer.CoverageSpec{Scope: scope, Connected: true, Complete: true, LastSuccess: time.Now()}
				if err := c.st.Create(ctx, observer.NewCoverage(coverage)); err != nil {
					t.Fatal(err)
				}
				handled, err = c.queue.prune(ctx, entry, rev)
			} else if scenario != "delete" {
				if len(writes) != 0 {
					t.Fatalf("protected removal dispatched writes: %v", writes)
				}
				admitted := scenario != "paused" && scenario != "retained policy"
				if handled != admitted || (err != nil) != admitted {
					t.Fatalf("unexpected prune result: %v, %v", handled, err)
				}
				return
			}
			if !handled || err != nil {
				t.Fatalf("placed prune did not finish: %v, %v", handled, err)
			}
			instancePath := "/1.0/instances/" + key.Name
			want := []memberRequest{
				{"node-b", http.MethodPut, instancePath, "node-b"},
				{"node-b", http.MethodPut, instancePath + "/state", "node-b"},
				{"node-b", http.MethodDelete, instancePath, "node-b"},
			}
			if len(writes) != len(want) || writes[0] != want[0] || writes[1] != want[1] || writes[2] != want[2] {
				t.Fatalf("prune dispatch = %v, want %v", writes, want)
			}
			entry, err = c.store.Get(ctx, key)
			if err != nil || entry.Applied != nil || entry.Pending != nil {
				t.Fatalf("prune did not close the journal record: %+v, %v", entry, err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.instances[key.Name] != nil || len(f.volumes) != 2 {
				t.Fatal("expected only the placed instance to be removed")
			}
		})
	}
}

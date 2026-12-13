package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
	"github.com/sphr2k/incus-ops/internal/reconcile"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeClusterCreateRecovery(t *testing.T) {
	dir := os.Getenv("INCUS_CLUSTER_FIXTURE_TLS")
	if dir == "" {
		t.Skip("requires disposable cluster fixture")
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	incusConfig := incusapi.Config{Endpoint: os.Getenv("INCUS_CLUSTER_FIXTURE_ENDPOINT"), Project: "cluster-fixture", ServerCertPEM: read("server.crt"), ClientCertPEM: read("client.crt"), ClientKeyPEM: read("client.key")}
	c, err := incusapi.Connect(t.Context(), incusConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.EnsureClusterID(t.Context(), uuid.New()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	t.Run("plan local volumes", func(t *testing.T) {
		ctx := t.Context()
		var members []manifest.MemberEnrollment
		for _, name := range []string{"node-a", "node-b"} {
			id, err := uuid.Parse(strings.TrimSpace(read(name + ".enrollment")))
			if err != nil {
				t.Fatal(err)
			}
			members = append(members, manifest.MemberEnrollment{Name: name, ID: id})
		}
		path := filepath.Join(t.TempDir(), "journal")
		cfg := Config{ControllerID: uuid.New(), Incus: incusConfig, JournalPath: path}
		cfg.Git.URL, cfg.Git.Ref, cfg.Git.Path = "https://example.invalid/fixture.git", "refs/heads/main", "resources"
		binding, err := journalBinding(cfg)
		if err == nil {
			binding.Server, err = c.ClusterID(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		store, err := journal.InitializeCluster(ctx, path, binding, members)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if store != nil {
				_ = store.Close()
			}
		})
		var docs []io.Reader
		for _, member := range members {
			docs = append(docs, strings.NewReader(fmt.Sprintf(`{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: missing-fixture-volume}, spec: {pool: local, placement: {member: %s}}}`, member.Name)))
			docs = append(docs, strings.NewReader(fmt.Sprintf(`{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: sweep-fixture-volume}, spec: {pool: local, placement: {member: %s}}}`, member.Name)))
		}
		set, err := manifest.DecodeCluster(c.Project(), []string{"node-a", "node-b"}, docs...)
		if err != nil {
			t.Fatal(err)
		}
		rev, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), set, nil)
		if err != nil {
			t.Fatal(err)
		}

		for _, member := range members {
			key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: c.Project(), Pool: "local", Name: "data", Member: member.ID.String()}
			if _, err := reconcile.PlanClusterVolume(ctx, c, store, key, manifest.StorageVolumeFields{}); !errors.Is(err, journal.ErrOwnership) {
				t.Fatalf("unowned volume on %s: %v", member.Name, err)
			}
			key.Name = "missing-fixture-volume"
			plan, err := reconcile.PlanClusterVolume(ctx, c, store, key, manifest.StorageVolumeFields{})
			if err != nil || plan.Action != reconcile.PlanCreate {
				t.Fatalf("missing volume on %s: %v", member.Name, err)
			}
			if member.Name == "node-b" {
				// Simulate an interrupted create after Incus accepted it and before
				// the reconciler recorded any observation.
				projection, err := ownership.VolumeProjection(plan.Create.StorageVolumePut, plan.Fields)
				if err != nil {
					t.Fatal(err)
				}
				spec, err := json.Marshal(manifest.StorageVolumeFields{})
				if err != nil {
					t.Fatal(err)
				}
				req := journal.Request{Key: key, Revision: rev, Action: journal.Create, Lifecycle: journal.Persistent,
					DesiredHash: journal.Hash(spec), Postcondition: journal.Hash(projection), OwnedFields: plan.Fields}
				marker, err := store.NextMarker(ctx, req)
				if err != nil {
					t.Fatal(err)
				}
				writer, err := incusapi.NewClusterVolumeWriter(c)
				if err != nil {
					t.Fatal(err)
				}
				post := plan.Create
				post.Config = maps.Clone(post.Config)
				if post.Config == nil {
					post.Config = make(api.ConfigMap)
				}
				maps.Copy(post.Config, marker.Values())
				if err := writer.Create(ctx, member.Name, member.ID, key.Pool, post); err != nil {
					t.Fatal(err)
				}
				entry, err := store.Get(ctx, key)
				if err != nil || entry.Applied != nil {
					t.Fatalf("unobserved volume recorded as applied: %+v, %v", entry, err)
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				store, err = journal.OpenCluster(ctx, path, binding, members)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := dispatchClusterVolumeCreate(ctx, c, store, func(context.Context, manifest.Identity, journal.Revision) error { return nil }, rev, key, members); err != nil {
				t.Fatal(err)
			}

			entry, err := store.Get(ctx, key)
			if err != nil || entry.Applied == nil {
				t.Fatalf("create did not settle on %s: %v", member.Name, err)
			}

		}
		if err := reconcileClusterVolumeCreates(ctx, c, store, func(context.Context, manifest.Identity, journal.Revision) error { return nil }, rev, members); err != nil {
			t.Fatalf("initial volume sweep: %v", err)
		}

		for _, member := range members {
			key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: c.Project(), Pool: "local", Name: "sweep-fixture-volume", Member: member.ID.String()}
			entry, err := store.Get(ctx, key)
			if err != nil || entry.Applied == nil {
				t.Fatalf("volume sweep did not settle on %s: %v", member.Name, err)
			}
		}
		if err := reconcileClusterVolumeCreates(ctx, c, store, func(context.Context, manifest.Identity, journal.Revision) error { return nil }, rev, members); err != nil {
			t.Fatalf("idempotent volume sweep: %v", err)
		}

	})
}

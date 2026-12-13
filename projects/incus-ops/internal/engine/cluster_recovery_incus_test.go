package engine

import (
	"context"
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
	"os/exec"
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
		binding, err := clusterJournalBinding(ctx, c, cfg)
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
			if member.Name == "node-a" {
				if err := dispatchClusterVolumeCreate(ctx, c, store, func(context.Context, manifest.Identity, journal.Revision) error { return nil }, rev, key, members); err != nil {
					t.Fatal(err)
				}
			} else {
				projection, err := ownership.VolumeProjection(plan.Create.StorageVolumePut, plan.Fields)
				if err != nil {
					t.Fatal(err)
				}
				digest := journal.Hash(projection)
				intent, err := store.Prepare(ctx, journal.Request{Key: key, Revision: rev, Action: journal.Create, Lifecycle: journal.Persistent, DesiredHash: digest, Postcondition: digest, OwnedFields: plan.Fields})
				if err != nil {
					t.Fatal(err)
				}
				writer, err := incusapi.NewClusterVolumeWriter(c)
				if err != nil {
					t.Fatal(err)
				}
				lost := false
				err = store.Submit(ctx, key, intent.ID, func(ctx context.Context, pending journal.Intent) (uuid.UUID, error) {
					post := plan.Create
					post.Config = maps.Clone(post.Config)
					if post.Config == nil {
						post.Config = make(api.ConfigMap)
					}
					maps.Copy(post.Config, pending.Marker.Values())
					if err := writer.Create(ctx, member.Name, member.ID, key.Pool, post); err != nil {
						return uuid.Nil, err
					}
					lost = true
					return uuid.Nil, errors.New("simulated lost volume create response")
				})
				if !lost || !errors.Is(err, journal.ErrUncertain) {
					t.Fatalf("expected uncertain volume create: %v", err)
				}
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				if err := reconcile.RecoverClusterVolumeCreate(canceled, c, store, key); !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled volume recovery: %v", err)
				}
				outstanding, err := store.Get(ctx, key)
				if err != nil || outstanding.Pending == nil || outstanding.Pending.ID != intent.ID || outstanding.Pending.Phase != journal.Uncertain || outstanding.Applied != nil {
					t.Fatalf("canceled recovery changed the pending intent: %v", err)
				}

				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				if err := RecoverClusterJournal(ctx, cfg, members); err != nil {
					t.Fatal(err)
				}
				store, err = journal.OpenCluster(ctx, path, binding, members)
				if err != nil {
					t.Fatal(err)
				}
			}

			entry, err := store.Get(ctx, key)
			if err != nil || entry.Applied == nil || entry.Pending != nil {
				t.Fatalf("create did not settle on %s: %v", member.Name, err)
			}

		}
		if err := reconcileClusterVolumeCreates(ctx, c, store, func(context.Context, manifest.Identity, journal.Revision) error { return nil }, rev, members); err != nil {
			t.Fatalf("initial volume sweep: %v", err)
		}

		for _, member := range members {
			key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: c.Project(), Pool: "local", Name: "sweep-fixture-volume", Member: member.ID.String()}
			entry, err := store.Get(ctx, key)
			if err != nil || entry.Applied == nil || entry.Pending != nil {
				t.Fatalf("volume sweep did not settle on %s: %v", member.Name, err)
			}
		}
		if err := reconcileClusterVolumeCreates(ctx, c, store, func(context.Context, manifest.Identity, journal.Revision) error { return nil }, rev, members); err != nil {
			t.Fatalf("idempotent volume sweep: %v", err)
		}

	})

	t.Run("recover create after lost reply", func(t *testing.T) {
		ctx := t.Context()
		cfg := Config{ControllerID: uuid.New(), Incus: incusConfig}
		cfg.Git.URL, cfg.Git.Ref, cfg.Git.Path = "https://example.invalid/fixture.git", "refs/heads/main", "resources"
		binding, err := clusterJournalBinding(ctx, c, cfg)
		if err != nil {
			t.Fatal(err)
		}
		id, err := uuid.Parse(strings.TrimSpace(read("node-b.enrollment")))
		if err != nil {
			t.Fatal(err)
		}
		members := []manifest.MemberEnrollment{{Name: "node-b", ID: id}}
		path := filepath.Join(t.TempDir(), "journal")
		cfg.JournalPath = path
		j, err := journal.InitializeCluster(ctx, path, binding, members)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if j != nil {
				_ = j.Close()
			}
		}()
		set, err := manifest.DecodeCluster("cluster-fixture", []string{"node-b"}, strings.NewReader(`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: recover-node-b}, spec: {incus: {type: container}, placement: {member: node-b}}}`))
		if err != nil {
			t.Fatal(err)
		}
		rev, err := j.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), set, nil)
		if err != nil {
			t.Fatal(err)
		}
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: "cluster-fixture", Name: "recover-node-b"}
		description := "recovery fixture"
		fields := []ownership.Field{{Kind: ownership.Description}}
		projection, err := ownership.InstanceProjection(api.InstancePut{Description: description}, fields)
		if err != nil {
			t.Fatal(err)
		}
		intent, err := j.Prepare(ctx, journal.Request{Key: key, Member: id.String(), Revision: rev, Action: journal.Create, Lifecycle: journal.Persistent, DesiredHash: journal.Hash([]byte(description)), Postcondition: journal.Hash(projection), OwnedFields: fields})
		if err != nil {
			t.Fatal(err)
		}
		writer, err := incusapi.NewClusterInstanceWriter(c)
		if err != nil {
			t.Fatal(err)
		}
		var native uuid.UUID
		err = j.Submit(ctx, key, intent.ID, func(ctx context.Context, pending journal.Intent) (uuid.UUID, error) {
			if pending.Member != id.String() {
				return uuid.Nil, journal.ErrNotSubmitted
			}
			config := pending.Marker.Values()
			op, err := writer.Create(ctx, "node-b", id, api.InstancesPost{Name: key.Name, Type: api.InstanceTypeContainer, Source: api.InstanceSource{Type: "image", Fingerprint: os.Getenv("INCUS_CLUSTER_FIXTURE_IMAGE")}, InstancePut: api.InstancePut{Description: description, Config: config, Architecture: os.Getenv("INCUS_CLUSTER_FIXTURE_ARCH"), Devices: map[string]map[string]string{"root": {"type": "disk", "pool": "local", "path": "/"}}}})
			if err != nil {
				return op, err
			}
			native = op
			return uuid.Nil, errors.New("simulated lost create response")
		})
		if !errors.Is(err, journal.ErrUncertain) || native == uuid.Nil {
			t.Fatalf("expected uncertain create: %v", err)
		}
		if err := j.Close(); err != nil {
			t.Fatal(err)
		}
		j, err = journal.OpenCluster(ctx, path, binding, members)
		if err != nil {
			t.Fatal(err)
		}
		entry, err := j.Get(ctx, key)
		if err != nil || entry.Pending == nil || entry.Pending.Member != id.String() || entry.Pending.Operation != uuid.Nil {
			t.Fatalf("lost recovery provenance: %v", err)
		}
		// Wait only in the harness, not in recovery: the reopened journal does not know the native operation ID.
		result, err := c.WaitOperationOnMember(ctx, "node-b", id, native)
		if err != nil || result.StatusCode != api.Success {
			t.Fatalf("fixture operation: %v", err)
		}
		setDescription := func(value string) {
			t.Helper()
			live, etag, err := c.GetEnrolledMemberInstance(ctx, "node-b", id, key.Name)
			if err != nil {
				t.Fatal(err)
			}
			put := live.Writable()
			put.Description = value
			op, err := writer.Update(ctx, "node-b", id, key.Name, etag, put)
			if err != nil {
				t.Fatal(err)
			}
			result, err := c.WaitOperationOnMember(ctx, "node-b", id, op)
			if err != nil || result.StatusCode != api.Success {
				t.Fatalf("fixture drift update: %v", err)
			}
		}
		setDescription("out-of-band drift")
		if err := j.Close(); err != nil {
			t.Fatal(err)
		}
		if err := RecoverClusterJournal(ctx, cfg, members); !errors.Is(err, reconcile.ErrRecovery) {
			t.Fatalf("drift recovery: %v", err)
		}
		j, err = journal.OpenCluster(ctx, path, binding, members)
		if err != nil {
			t.Fatal(err)
		}
		entry, err = j.Get(ctx, key)
		if err != nil || entry.Pending == nil || entry.Pending.Phase != journal.Uncertain || entry.Applied != nil {
			t.Fatalf("drift changed durable recovery state: %v", err)
		}
		setDescription(description)
		if err := j.Close(); err != nil {
			t.Fatal(err)
		}
		runtime := os.Getenv("INCUS_CLUSTER_FIXTURE_RUNTIME")
		if runtime == "" {
			t.Fatal("fixture runtime binary is required")
		}
		cmd := exec.CommandContext(ctx, runtime, "reconcile", "recover-cluster",
			"-endpoint", cfg.Incus.Endpoint, "-project", cfg.Incus.Project,
			"-url", cfg.Git.URL, "-ref", cfg.Git.Ref, "-path", cfg.Git.Path,
			"-journal", path, "-controller-id", cfg.ControllerID.String(),
			"-server-cert", filepath.Join(dir, "server.crt"), "-client-cert", filepath.Join(dir, "client.crt"),
			"-client-key", filepath.Join(dir, "client.key"), "-enrollment", "node-b="+id.String())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("runtime recovery: %v: %s", err, out)
		}
		j, err = journal.OpenCluster(ctx, path, binding, members)
		if err != nil {
			t.Fatal(err)
		}
		entry, err = j.Get(ctx, key)
		if err != nil || entry.Pending != nil || entry.Applied == nil || entry.Applied.Member != id.String() {
			t.Fatalf("create did not settle on original member: %v", err)
		}
	})

}

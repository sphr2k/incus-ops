package incusapi

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

// The disposable cluster fixture creates a custom volume named data in pool
// local on each member, with description set to that member's name. This test
// exercises native routing and ETag enforcement on the fixture volumes.
func TestNativeClusterLocalVolumeRouting(t *testing.T) {
	dir := os.Getenv("INCUS_CLUSTER_FIXTURE_TLS")
	if dir == "" {
		t.Skip("requires a disposable two-member Incus fixture")
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	c, err := Connect(t.Context(), Config{Endpoint: os.Getenv("INCUS_CLUSTER_FIXTURE_ENDPOINT"), Project: "cluster-fixture", ServerCertPEM: read("server.crt"), ClientCertPEM: read("client.crt"), ClientKeyPEM: read("client.key")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	for _, member := range []string{"node-a", "node-b"} {
		t.Run(member, func(t *testing.T) {
			markerFile := "node-a.enrollment"
			if member == "node-b" {
				markerFile = "node-b.enrollment"
			}
			id, err := uuid.Parse(strings.TrimSpace(read(markerFile)))
			if err != nil {
				t.Fatal(err)
			}
			volumes, err := c.ListEnrolledMemberCustomVolumes(t.Context(), member, id, "local")
			if err != nil {
				t.Fatal(err)
			}
			if len(volumes) != 1 || volumes[0].Name != "data" || volumes[0].Description != member {
				t.Fatal("member inventory did not isolate the local fixture volume")
			}
			if foreign, err := c.ListEnrolledMemberCustomVolumes(t.Context(), member, uuid.New(), "local"); foreign != nil || !errors.Is(err, ErrClusterMember) {
				t.Fatal("incorrect enrollment was not rejected")
			}
			volume, etag, err := c.GetMemberCustomVolume(t.Context(), member, "local", "data")
			if err != nil || volume == nil || volume.Description != member || !ExactETag(etag) {
				t.Fatalf("member point lookup did not match fixture: %v", err)
			}
		})
	}
	t.Run("targeted update", func(t *testing.T) {
		ctx := t.Context()
		volume, etag, err := c.GetMemberCustomVolume(ctx, "node-a", "local", "data")
		if err != nil || !ExactETag(etag) {
			t.Fatalf("read update precondition: %v", err)
		}
		put := volume.Writable()
		// Incus 7.7 hashes the volume configuration, not its description.
		put.Config = maps.Clone(put.Config)
		if put.Config == nil {
			put.Config = make(api.ConfigMap)
		}
		put.Config["user.fixture-revision"] = "updated"
		put.Description = "updated-on-node-a"
		id, err := uuid.Parse(strings.TrimSpace(read("node-a.enrollment")))
		if err != nil {
			t.Fatal(err)
		}
		writer, err := NewClusterVolumeWriter(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Update(ctx, "node-a", uuid.New(), "local", "data", etag, put); !errors.Is(err, ErrNotDispatched) {
			t.Fatalf("wrong enrollment: %v", err)
		}
		if err := writer.Update(ctx, "node-a", id, "local", "data", etag, put); err != nil {
			t.Fatal(err)
		}
		put.Description = "stale update"
		if err := writer.Update(ctx, "node-a", id, "local", "data", etag, put); !errors.Is(err, ErrNotDispatched) {
			t.Fatalf("stale preflight: %v", err)
		}
		target := c.server.WithContext(ctx).UseTarget("node-a")
		if err := target.UpdateStoragePoolVolume("local", "custom", "data", put, etag); !api.StatusErrorCheck(err, http.StatusPreconditionFailed) {
			t.Fatalf("native stale rejection: %v", err)
		}

		for member, description := range map[string]string{"node-a": "updated-on-node-a", "node-b": "node-b"} {
			got, _, err := c.GetMemberCustomVolume(ctx, member, "local", "data")
			if err != nil || got.Description != description {
				t.Fatalf("unexpected volume after targeted update on %s: %v", member, err)
			}
		}
		post := api.StorageVolumesPost{Name: "data", Type: "custom"}
		if err := writer.Create(ctx, "node-a", id, "local", post); !errors.Is(err, ErrNotDispatched) {
			t.Fatalf("duplicate create: %v", err)
		}
		post.Name = "created-by-writer"
		if err := writer.Create(ctx, "node-a", id, "local", post); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := c.server.WithContext(context.WithoutCancel(ctx)).UseTarget("node-a").DeleteStoragePoolVolume("local", "custom", post.Name); err != nil {
				t.Error(err)
			}
		})
		if _, _, err := c.GetMemberCustomVolume(ctx, "node-a", "local", post.Name); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.GetMemberCustomVolume(ctx, "node-b", "local", post.Name); !api.StatusErrorCheck(err, http.StatusNotFound) {
			t.Fatalf("unexpected sibling result: %v", err)
		}

	})

	t.Run("targeted instance create", func(t *testing.T) {
		fingerprint := os.Getenv("INCUS_CLUSTER_FIXTURE_IMAGE")
		if fingerprint == "" {
			t.Fatal("fixture image is required")
		}
		writer, err := NewClusterInstanceWriter(c)
		if err != nil {
			t.Fatal(err)
		}
		for _, member := range []string{"node-a", "node-b"} {
			ctx := t.Context()
			id, err := uuid.Parse(strings.TrimSpace(read(member + ".enrollment")))
			if err != nil {
				t.Fatal(err)
			}
			name := "placed-" + member
			payload := api.InstancesPost{Name: name, Type: api.InstanceTypeContainer, Source: api.InstanceSource{Type: "image", Fingerprint: fingerprint}, InstancePut: api.InstancePut{Architecture: os.Getenv("INCUS_CLUSTER_FIXTURE_ARCH"), Config: api.ConfigMap{"raw.lxc": "lxc.signal.halt = SIGTERM"}, Devices: map[string]map[string]string{"root": {"type": "disk", "pool": "local", "path": "/"}}}}
			op, err := writer.Create(ctx, member, id, payload)
			if err != nil {
				t.Fatal(err)
			}
			result, err := (&Writer{Client: c}).WaitOperation(ctx, op)
			if err != nil || result.StatusCode != api.Success {
				t.Fatalf("create operation: %v, %v", result, err)
			}
			if got, err := c.OperationOnMember(ctx, member, id, op); err != nil || got.StatusCode != api.Success {
				t.Fatalf("member operation readback: %v", err)
			}

			instance, etag, err := c.GetEnrolledMemberInstance(ctx, member, id, name)
			if err != nil || instance.StatusCode != api.Stopped {
				t.Fatalf("placement/readback: %v", err)
			}
			put := instance.Writable()
			put.Description = "updated-on-" + member
			wrong := "node-a"
			if member == wrong {
				wrong = "node-b"
			}
			wrongID, err := uuid.Parse(strings.TrimSpace(read(wrong + ".enrollment")))
			if err != nil {
				t.Fatal(err)
			}
			if got, err := c.OperationOnMember(ctx, wrong, wrongID, op); got != nil || !errors.Is(err, ErrClusterMember) {
				t.Fatalf("operation from another member accepted: %v", err)
			}

			if _, err := writer.Update(ctx, wrong, wrongID, name, etag, put); !errors.Is(err, ErrNotDispatched) {
				t.Fatalf("wrong-member update: %v", err)
			}
			op, err = writer.Update(ctx, member, id, name, etag, put)
			if err != nil {
				t.Fatal(err)
			}
			result, err = (&Writer{Client: c}).WaitOperation(ctx, op)
			if err != nil || result.StatusCode != api.Success {
				t.Fatalf("update operation: %v, %v", result, err)
			}
			updated, _, err := c.GetEnrolledMemberInstance(ctx, member, id, name)
			if err != nil || updated.Description != put.Description {
				t.Fatalf("update readback: %v", err)
			}
			incarnation, err := uuid.Parse(updated.Config["volatile.uuid"])
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range []struct {
				action string
				status api.StatusCode
			}{{"start", api.Running}, {"stop", api.Stopped}} {
				op, err := writer.ChangePower(ctx, member, id, name, incarnation, step.action)
				if err != nil {
					t.Fatal(err)
				}
				result, err := (&Writer{Client: c}).WaitOperation(ctx, op)
				if err != nil || result.StatusCode != api.Success {
					t.Fatalf("%s operation: %v, %v", step.action, result, err)
				}
				live, _, err := c.GetEnrolledMemberInstance(ctx, member, id, name)
				if err != nil || live.StatusCode != step.status {
					t.Fatalf("%s readback: %v", step.action, err)
				}
			}

		}
	})

}

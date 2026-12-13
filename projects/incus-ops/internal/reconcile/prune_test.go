package reconcile

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func pruneRuntimeSnapshot(t *testing.T, policy string, prune bool) manifest.Set {
	t.Helper()
	root := "../../examples/monitoring/gitops/"
	var readers []io.Reader
	for _, file := range []string{"management.yaml", "providers.yaml"} {
		raw, err := os.ReadFile(root + file)
		if err != nil {
			t.Fatal(err)
		}
		doc := strings.ReplaceAll(string(raw), "project: monitoring", "project: "+project)
		if file == "management.yaml" {
			doc = strings.Replace(doc, manifest.Version, manifest.LifecycleVersion, 1)
			if !prune {
				doc = strings.Replace(doc, "spec:\n", "spec:\n  prune: false\n", 1)
			}
		}
		readers = append(readers, strings.NewReader(doc))
	}
	if policy != "" {
		readers = append(readers, strings.NewReader(`
apiVersion: incus-ops.io/v1alpha3
kind: Instance
metadata: {name: test-workload}
spec:
  powerState: Unmanaged
  deletionPolicy: `+policy+`
  incus:
    type: container
    source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
`))
	}
	set, err := manifest.Decode(project, readers...)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestEffectiveInstanceDeletionPolicyThroughNativePrune(t *testing.T) {
	for _, initial := range []string{"Retain", "Delete"} {
		t.Run(initial, func(t *testing.T) {
			ctx := t.Context()
			a, daemon, store, rev, _ := testApplier(t)
			serveAuthoritativeOperations(daemon, "{}")
			incarnation := uuid.NewString()
			replacement := uuid.NewString()
			deletes := 0
			restricted := false
			daemon.change(func(f *fixture) {
				previous := f.intercept
				f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
					switch r.URL.Path {
					case "/1.0/projects/" + project:
						reply(w, http.StatusOK, api.Project{Name: project, ProjectPut: api.ProjectPut{Config: api.ConfigMap{"restricted": map[bool]string{true: "true", false: "false"}[restricted]}}})
						return true
					case "/1.0/instances/" + name + "/snapshots", "/1.0/instances/" + name + "/backups":
						reply(w, http.StatusOK, []string{})
						return true
					case "/1.0/instances/" + name:
						if r.Method == http.MethodDelete {
							deletes++
							f.loseResponse = true
							f.accept(w)
							return true
						}
						if r.Method == http.MethodGet && f.workload != nil && f.workload.Config["volatile.uuid"] == "" {
							f.workload.Config["volatile.uuid"] = incarnation
							f.workload.Config["image.type"] = "oci"
							f.workload.Config["boot.autostart"] = "false"
							f.workload.Config["boot.autorestart"] = "false"
							f.workload.ExpandedConfig = f.workload.Config
							f.workload.ExpandedDevices = api.DevicesMap{"root": {"type": "disk", "path": "/", "pool": pool}}
						}
					}
					return previous(w, r)
				}
			})
			activate := func(letter, policy string, enabled bool) manifest.Set {
				t.Helper()
				set := pruneRuntimeSnapshot(t, policy, enabled)
				var err error
				rev, err = store.ActivateIncludedSnapshot(ctx, rev, strings.Repeat(letter, 40), set, nil)
				if err != nil {
					t.Fatal(err)
				}
				return set
			}
			first := activate("b", initial, true)
			if err := a.Instance(ctx, first.Instances[len(first.Instances)-1], rev); err != nil {
				t.Fatal(err)
			}
			opposite := "Delete"
			if initial == "Delete" {
				opposite = "Retain"
			}
			activate("c", opposite, true) // The writer never applies this revision.
			activate("d", "", false)
			if _, allowed, err := store.PruneTarget(ctx, rev, instanceKey); allowed || err != nil {
				t.Fatalf("paused prune: %t, %v", allowed, err)
			}
			activate("e", opposite, true)
			if _, allowed, err := store.PruneTarget(ctx, rev, instanceKey); allowed || err != nil {
				t.Fatalf("reintroduced declaration: %t, %v", allowed, err)
			}
			activate("f", "", true)
			target, allowed, err := store.PruneTarget(ctx, rev, instanceKey)
			if err != nil || allowed != (initial == "Delete") {
				t.Fatalf("effective %s yielded %t, %v", initial, allowed, err)
			}
			if !allowed {
				daemon.change(func(f *fixture) { f.workload.Name = "renamed-workload" })
				daemon.change(func(f *fixture) {
					previous := f.intercept
					f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
						if r.Method == http.MethodGet && r.URL.Path == "/1.0/instances/"+name {
							replyError(w, http.StatusNotFound)
							return true
						}
						if r.Method == http.MethodGet && r.URL.Path == "/1.0/instances/renamed-workload" {
							w.Header().Set("ETag", f.instanceTag())
							reply(w, http.StatusOK, f.workload)
							return true
						}
						return previous(w, r)
					}
				})
				if err := a.Retain(ctx, instanceKey, rev); err != nil {
					t.Fatal(err)
				}
				entry, err := store.Get(ctx, instanceKey)
				if err != nil || entry.Applied == nil || !entry.Applied.Retained || entry.Applied.NativeUUID != incarnation {
					t.Fatalf("rename lost retained identity: %+v, %v", entry.Applied, err)
				}
				return
			}
			// An imported replacement in an unrestricted project could be
			// indistinguishable from the original, even without duplicates.
			if err := a.Prune(ctx, target, rev, nil, func() error { return nil }); !errors.Is(err, journal.ErrOwnership) {
				t.Fatalf("unrestricted import was eligible: %v", err)
			}
			daemon.change(func(f *fixture) { restricted = true })
			if err := a.Prune(ctx, target, rev, nil, func() error { return nil }); err == nil {
				t.Fatal("expected disconnect before admission")
			}
			// The first request is still in transit. Incus reports no operations.
			activate("1", "", false)
			if _, err := a.Recover(ctx, instanceKey, rev); !errors.Is(err, ErrRecovery) {
				t.Fatalf("idle inventory settled a delayed DELETE: %v", err)
			}
			activate("2", "", true)
			if err := a.Prune(ctx, target, rev, nil, func() error { return nil }); err == nil {
				t.Fatal("pruning resumed while admission was unknown")
			}
			daemon.change(func(f *fixture) {
				if deletes != 1 {
					t.Fatalf("sent %d requests before admission", deletes)
				}
				// The first request finally completes and the name is reused.
				f.workload = &api.Instance{InstancePut: api.InstancePut{Config: api.ConfigMap{"volatile.uuid": replacement}},
					Name: name, Project: project, StatusCode: api.Stopped, Type: "container"}
				f.etag++
			})
			if _, err := a.Recover(ctx, instanceKey, rev); err != nil {
				t.Fatalf("could not settle the original delete: %v", err)
			}
			if err := a.Prune(ctx, target, rev, nil, func() error { return nil }); !errors.Is(err, ErrGuard) {
				t.Fatalf("prior target remained eligible: %v", err)
			}
			daemon.change(func(f *fixture) {
				if deletes != 1 || f.workload.Config["volatile.uuid"] != replacement {
					t.Fatalf("replacement was mutated: %d deletes", deletes)
				}
			})
		})
	}
}

func TestVersionedVolumePolicyRetiresWithoutNativeDelete(t *testing.T) {
	ctx := t.Context()
	a, daemon, store, rev, _ := testApplier(t)
	set := pruneRuntimeSnapshot(t, "", true)
	volumes, err := manifest.Decode(project, strings.NewReader(`
apiVersion: incus-ops.io/v1alpha3
kind: StorageVolume
metadata: {name: persistent-data}
spec: {pool: test-pool, incus: {config: {size: 1GiB}}}
`))
	if err != nil {
		t.Fatal(err)
	}
	set.StorageVolumes = volumes.StorageVolumes
	rev, err = store.ActivateIncludedSnapshot(ctx, rev, strings.Repeat("b", 40), set, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Volume(ctx, volumes.StorageVolumes[0], rev); err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(ctx, volumeKey)
	if err != nil || entry.Applied == nil || entry.Applied.DeletionPolicy != "Delete" {
		t.Fatalf("verified volume creation did not apply policy: %+v, %v", entry.Applied, err)
	}
	rev, err = store.ActivateIncludedSnapshot(ctx, rev, strings.Repeat("c", 40), pruneRuntimeSnapshot(t, "", true), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, allowed, err := store.PruneTarget(ctx, rev, volumeKey); allowed || err != nil {
		t.Fatalf("native volume delete must remain gated: %t, %v", allowed, err)
	}
	if err := a.Retain(ctx, volumeKey, rev); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(f *fixture) {
		if f.volume == nil || f.changeCount != 1 {
			t.Fatal("retirement modified or deleted the custom volume")
		}
	})
}

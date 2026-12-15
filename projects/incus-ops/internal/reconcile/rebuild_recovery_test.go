package reconcile

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestDeclaredWorkloadReplansPartialRebuildAndInterruptedStart(t *testing.T) {
	for _, newerRoot := range []bool{false, true} {
		label := "retain-observed-root"
		if newerRoot {
			label = "supersede-observed-root"
		}
		t.Run(label, func(t *testing.T) {
			testWorkloadRebuildRecovery(t, newerRoot)
		})
	}
}

func testWorkloadRebuildRecovery(t *testing.T, newerRoot bool) {
	t.Helper()
	ctx := t.Context()
	f, cfg := testNativeConfig(t)
	writer := testNativeWriter(t, cfg)
	db := filepath.Join(t.TempDir(), "journal.db")
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	store, err := journal.Initialize(ctx, db, binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	newApplier := func() *Applier {
		t.Helper()
		a, err := New(writer, store, func(context.Context, manifest.Identity, journal.Revision) error { return nil }, Options{AllowPower: true})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := newApplier()
	reopen := func() {
		t.Helper()
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := journal.Open(ctx, db, binding)
		if err != nil {
			t.Fatal(err)
		}
		store = reopened
		a = newApplier()
	}
	advance := func(rev journal.Revision, commit string) journal.Revision {
		t.Helper()
		next, err := store.Activate(ctx, rev, strings.Repeat(commit, 40))
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	imageA, imageB, imageC := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	declared := desiredInstance()
	declared.APIVersion = manifest.LifecycleVersion
	declared.Spec.RootLifecycle = "Disposable"
	declared.Spec.UpdatePolicy = "RecreateRoot"
	allowRestart := true
	declared.Spec.AllowRestart = &allowRestart
	devices := map[string]map[string]string{
		"root": {"type": "disk", "path": "/", "pool": pool},
		"data": {"type": "disk", "path": "/data", "pool": pool, "source": volumeName},
	}
	declared.Spec.Incus.Devices = &devices
	incarnation := uuid.NewString()
	f.change(func(s *fixture) {
		s.volume = &api.StorageVolume{Name: volumeName, Project: project, Type: "custom", ContentType: "filesystem"}
		s.afterPower = func(_ *http.Request) {
			s.workload.Config["volatile.uuid"] = incarnation
			s.workload.Config["volatile.base_image"] = imageA
			s.workload.Config["image.type"] = "oci"
			s.workload.Config["oci.entrypoint"] = "/bin/a"
			s.workload.Config["oci.cwd"] = "/"
			s.workload.Config["oci.uid"] = "0"
			s.workload.Config["oci.gid"] = "0"
			s.workload.Architecture = "x86_64"
			s.workload.ExpandedConfig = s.workload.Config
			s.workload.ExpandedDevices = s.workload.Devices
			s.afterPower = nil
		}
	})
	revA := advance(journal.Revision{}, "a")
	if err := a.Instance(ctx, declared, revA); err != nil {
		t.Fatal(err)
	}
	var replacements []string
	var starts int
	serveAuthoritativeOperations(f, "{}")
	f.change(func(s *fixture) {
		s.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/1.0/instances/" + name + "/snapshots":
				reply(w, http.StatusOK, []string{})
			case "/1.0/images/" + imageB, "/1.0/images/" + imageC:
				reply(w, http.StatusOK, api.Image{
					Fingerprint: r.URL.Path[len("/1.0/images/"):], Architecture: "x86_64", Type: "container",
					ImagePut: api.ImagePut{Properties: map[string]string{"type": "oci"}},
				})
			case "/1.0/images/" + imageA + "/export":
				fixtureImageConfig(t, w, `{"process":{"args":["/bin/a"],"cwd":"/","user":{"uid":0,"gid":0}}}`)
			case "/1.0/images/" + imageB + "/export":
				fixtureImageConfig(t, w, `{"process":{"args":["/bin/b"],"cwd":"/","user":{"uid":1001,"gid":1001}}}`)
			case "/1.0/images/" + imageC + "/export":
				fixtureImageConfig(t, w, `{"process":{"args":["/bin/c"],"cwd":"/","user":{"uid":1002,"gid":1002}}}`)
			case "/1.0/instances/" + name + "/rebuild":
				payload := decode[api.InstanceRebuildPost](t, r)
				target := payload.Source.Fingerprint
				replacements = append(replacements, target)
				if r.Method != http.MethodPost || payload.Source.Type != "image" ||
					s.workload.StatusCode != api.Stopped || !nativeBootDisabled(s.workload) ||
					s.workload.Devices["data"]["source"] != volumeName || s.volume == nil {
					t.Error("unsafe root replacement")
					replyError(w, http.StatusBadRequest)
					return true
				}
				switch target {
				case imageB:
					// The response is lost. For the first C read, Incus
					// still exposes the old config, including the root fingerprint.
					s.loseResponse = true
				case imageC:
					if s.workload.Config["oci.entrypoint"] != "" || s.workload.Config["limits.cpu"] != "1" {
						t.Error("C inherited stale OCI defaults or replayed B configuration")
					}
					s.workload.Config["volatile.base_image"] = imageC
					s.workload.Config["oci.entrypoint"] = "/bin/c"
					s.workload.Config["oci.cwd"] = "/"
					s.workload.Config["oci.uid"] = "1002"
					s.workload.Config["oci.gid"] = "1002"
					s.etag++
				default:
					t.Errorf("unexpected replacement image %s", target)
				}
				s.changeCount++
				s.accept(w)
			default:
				return false
			}
			return true
		}
	})
	stage := func(rev journal.Revision, target string) journal.Digest {
		t.Helper()
		source := *declared.Spec.Incus.Source
		source.Alias = "demo@sha256:" + target
		declared.Spec.Incus.Source = &source
		root, err := InstanceRootSource(declared, nil)
		if err != nil {
			t.Fatal(err)
		}
		imageKey, err := digest([]string{string(root), "x86_64"})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.RecordStagedImage(ctx, rev, imageKey, journal.Digest(target)); err != nil {
			t.Fatal(err)
		}
		return root
	}
	revB := advance(revA, "b")
	wantRoot := stage(revB, imageB)
	configB := map[string]string{"limits.cpu": "2"}
	declared.Spec.Incus.Config = &configB
	if err := a.Instance(ctx, declared, revB); !errors.Is(err, ErrRecovery) {
		t.Fatalf("B response loss should interrupt the rebuild: %v", err)
	}

	reopen()
	revC := advance(revB, "c")
	target, entrypoint := imageB, "/bin/b"
	wantReplacements := []string{imageB}
	if newerRoot {
		target, entrypoint = imageC, "/bin/c"
		wantReplacements = append(wantReplacements, imageC)
		wantRoot = stage(revC, target)
	}
	configC := map[string]string{"limits.cpu": "3", "boot.autostart": "true"}
	declared.Spec.Incus.Config = &configC
	// Incus retains the data volume through rebuild. C moves the mount.
	devices["data"] = map[string]string{"type": "disk", "path": "/new-data", "pool": pool, "source": volumeName}
	const inFlight = `{"running":[{"id":"00000000-0000-4000-8000-000000000001","status_code":103}]}`
	serveAuthoritativeOperations(f, inFlight)
	var blockedAt int
	f.change(func(s *fixture) { blockedAt = s.changeCount })
	assertBlocked := func() {
		t.Helper()
		if err := a.Instance(ctx, declared, revC); !errors.Is(err, ErrRecovery) {
			t.Fatalf("active replacement must block reconciliation: %v", err)
		}
		f.change(func(s *fixture) {
			if s.changeCount != blockedAt || len(replacements) != 1 || starts != 0 {
				t.Fatal("reconciler mutated the instance while replacement was active")
			}
		})
	}
	assertBlocked()
	f.change(func(s *fixture) {
		// Incus now proves the root was replaced, while the separate local
		// config write still has the OCI defaults from A.
		s.workload.Config["volatile.base_image"] = imageB
		s.etag++
	})
	assertBlocked()
	serveAuthoritativeOperations(f, "{}")
	if newerRoot {
		manual := declared
		manual.APIVersion = manifest.InstanceVersion
		var required *RebuildApprovalRequired
		if err := a.Instance(ctx, manual, revC); !errors.As(err, &required) {
			t.Fatalf("superseding root requires current authorization: %v", err)
		}
		f.change(func(s *fixture) {
			if s.changeCount != blockedAt || s.workload.Config["oci.entrypoint"] != "/bin/a" {
				t.Fatal("unapproved replacement changed the existing root configuration")
			}
		})
	}
	f.change(func(s *fixture) {
		s.afterPower = func(_ *http.Request) {
			starts++
			if s.workload.StatusCode != api.Running || s.workload.Config["volatile.base_image"] != target ||
				s.workload.Config["oci.entrypoint"] != entrypoint || s.workload.Config["limits.cpu"] != "3" ||
				s.workload.Devices["data"]["path"] != "/new-data" {
				t.Error("power changed before C image, mounts and configuration were ready")
			}
			s.loseResponse = true
			previous := s.intercept
			s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == "/1.0/operations" {
					reply(w, http.StatusOK, map[string][]api.Operation{"running": {{ID: "00000000-0000-4000-8000-000000000002", StatusCode: api.Running}}})
					return true
				}
				return previous(w, r)
			}
			s.afterPower = nil
		}
	})
	if err := a.Instance(ctx, declared, revC); !errors.Is(err, ErrRecovery) {
		t.Fatalf("expected the lost start response to interrupt reconciliation: %v", err)
	}
	reopen()
	serveAuthoritativeOperations(f, "{}")
	if err := a.Instance(ctx, declared, revC); err != nil {
		t.Fatalf("recover C after start response loss: %v", err)
	}
	var writes int
	f.change(func(s *fixture) { writes = s.changeCount })
	if err := a.Instance(ctx, declared, revC); err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		if s.changeCount != writes || starts != 1 || !slices.Equal(replacements, wantReplacements) ||
			s.workload.Config["volatile.uuid"] != incarnation || s.workload.Config["boot.autostart"] != "true" ||
			s.workload.Devices["data"]["source"] != volumeName || s.volume == nil {
			t.Fatalf("expected one start and stable convergence with replacements %v, got %v", wantReplacements, replacements)
		}
	})
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Applied == nil || entry.Applied.RootSource != wantRoot {
		t.Fatalf("C did not settle on the observed root: %+v, %v", entry, err)
	}
}

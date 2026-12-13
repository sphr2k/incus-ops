package reconcile

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"maps"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
)

func TestNativeRootReplacementNeedsExactApprovalAndPreservesAttachments(t *testing.T) {
	ctx := t.Context()
	a, daemon, journalStore, revision, _ := testApplier(t)
	desired := desiredInstance()
	allow := true
	desired.Spec.RootLifecycle = "Disposable"
	desired.Spec.UpdatePolicy = "RecreateRoot"
	desired.Spec.AllowRestart = &allow
	// Running unbound workloads carry the derived native autostart (ADR-037).
	config := map[string]string{"boot.autostart": "true"}
	if desired.Spec.Incus.Config != nil {
		config = maps.Clone(*desired.Spec.Incus.Config)
		config["boot.autostart"] = "true"
	}
	desired.Spec.Incus.Config = &config
	devices := map[string]map[string]string{
		"root": {"type": "disk", "path": "/", "pool": pool},
		"data": {"type": "disk", "path": "/data", "pool": pool, "source": volumeName},
	}
	owner := journalStore.Binding().Controller
	fileDigest := string(journal.Hash([]byte("generated configuration")))
	projectionSource := incusapi.FileProjectionPath(owner, fileDigest)
	projectionVolume := strings.TrimSuffix(projectionSource, "/content")
	const fileDevice = "ops-file-test"
	devices[fileDevice] = map[string]string{
		"type": "disk", "pool": pool, "source": projectionSource,
		"path": "/etc/fixture.conf", "readonly": "true", "required": "true",
	}
	desired.Spec.Incus.Devices = &devices
	profiles := []string{}
	desired.Spec.Incus.Profiles = &profiles
	if err := a.Instance(ctx, desired, revision); err != nil {
		t.Fatal(err)
	}
	oldImage := strings.Repeat("d", 64)
	newImage := strings.Repeat("e", 64)
	var rebuilds int
	exports := make(map[string]int)
	var stoppedExports int
	var snapshots, autoUpdate, foreignProjection bool
	daemon.change(func(f *fixture) {
		f.workload.Architecture = "x86_64"
		f.workload.Config["image.type"] = "oci"
		f.workload.Config["volatile.uuid"] = "synthetic-incarnation"
		f.workload.Config["volatile.base_image"] = oldImage
		f.workload.Config["oci.entrypoint"] = "/bin/old"
		f.workload.Config["oci.cwd"] = "/"
		f.workload.Config["oci.uid"] = "0"
		f.workload.Config["oci.gid"] = "0"
		f.workload.Config["user.external"] = "retained"
		f.workload.ExpandedConfig = f.workload.Config
		f.workload.ExpandedDevices = f.workload.Devices
		f.volume = &api.StorageVolume{Name: volumeName, Project: project, Type: "custom", ContentType: "filesystem"}
		f.etag++
		f.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case volumePath + "/" + projectionVolume:
				fileOwner := owner.String()
				if foreignProjection {
					fileOwner = "foreign-owner"
				}
				reply(w, http.StatusOK, api.StorageVolume{
					Name: projectionVolume, Project: project, Type: "custom", ContentType: "filesystem",
					StorageVolumePut: api.StorageVolumePut{Config: map[string]string{
						"user.incus-ops.file-owner": fileOwner, "user.incus-ops.file-digest": fileDigest, "security.shifted": "true",
					}},
				})
			case "/1.0/images/" + newImage:
				reply(w, http.StatusOK, api.Image{Fingerprint: newImage, Architecture: "x86_64", Type: "container",
					ImagePut: api.ImagePut{AutoUpdate: autoUpdate, Properties: map[string]string{"type": "oci"}}})
			case "/1.0/images/" + oldImage + "/export":
				exports[oldImage]++
				if f.workload.StatusCode == api.Stopped {
					stoppedExports++
				}
				fixtureImageConfig(t, w, `{"process":{"args":["/bin/old"],"cwd":"/","user":{"uid":0,"gid":0}}}`)
			case "/1.0/images/" + newImage + "/export":
				exports[newImage]++
				if f.workload.StatusCode == api.Stopped {
					stoppedExports++
				}
				fixtureImageConfig(t, w, `{"process":{"args":["/bin/new"],"cwd":"/","user":{"uid":1000,"gid":1000}}}`)
			case "/1.0/instances/" + name + "/snapshots":
				names := []string{}
				if snapshots {
					names = append(names, "/1.0/instances/"+name+"/snapshots/existing")
				}
				reply(w, http.StatusOK, names)
			case "/1.0/instances/" + name + "/rebuild":
				rebuilds++
				payload := decode[api.InstanceRebuildPost](t, r)
				if r.Method != http.MethodPost || payload.Source.Type != "image" || payload.Source.Fingerprint != newImage ||
					payload.Source.Server != "" || f.workload.StatusCode != api.Stopped || snapshots {
					t.Error("unsafe native rebuild request")
					replyError(w, http.StatusBadRequest)
					return true
				}
				f.workload.Config["volatile.base_image"] = newImage
				f.workload.Config["oci.entrypoint"] = "/bin/new"
				f.workload.Config["oci.uid"] = "1000"
				f.workload.Config["oci.gid"] = "1000"
				f.etag++
				f.changeCount++
				// Simulate a lost response after Incus replaced the root.
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Errorf("simulate rebuild response loss: %v", err)
					return true
				}
				_ = conn.Close()
			default:
				return false
			}
			return true
		}
	})

	next, err := journalStore.Activate(ctx, revision, strings.Repeat("b", 40))
	if err != nil {
		t.Fatal(err)
	}
	desired.Spec.Incus.Source.Alias = "demo@sha256:" + strings.Repeat("c", 64)
	targetSource, _ := digest(desired.Spec.Incus.Source)
	imageKey, _ := digest([]string{string(targetSource), "x86_64"})
	if err := journalStore.RecordStagedImage(ctx, next, imageKey, journal.Digest(newImage)); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(_ *fixture) { foreignProjection = true })
	if err := a.Instance(ctx, desired, next); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("foreign file projection must block root replacement: %v", err)
	}
	daemon.change(func(_ *fixture) { foreignProjection = false })
	daemon.change(func(_ *fixture) { autoUpdate = true })
	if err := a.Instance(ctx, desired, next); !errors.Is(err, incusapi.ErrOCIImage) {
		t.Fatalf("auto-updating image must not authorize a root replacement: %v", err)
	}
	daemon.change(func(_ *fixture) { autoUpdate = false })
	getApproval := func() journal.Digest {
		t.Helper()
		var needed *RebuildApprovalRequired
		if err := a.Instance(ctx, desired, next); !errors.As(err, &needed) || needed.Confirmation == "" {
			t.Fatalf("no exact approval challenge: %v", err)
		}
		return needed.Confirmation
	}
	approval := getApproval()
	a.options.RebuildApprovals = []journal.Digest{approval}
	daemon.change(func(f *fixture) {
		if f.changeCount != 2 || f.workload.StatusCode != api.Running {
			t.Fatal("an unapproved rebuild stopped or changed the instance")
		}
		snapshots = true
	})
	if err := a.Instance(ctx, desired, next); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("existing snapshot did not block rebuild: %v", err)
	}
	daemon.change(func(f *fixture) {
		snapshots = false
		f.workload.Config["user.external"] = "modified after plan"
		f.etag++
	})
	updatedApproval := getApproval()
	if approval == updatedApproval {
		t.Fatal("changed native state reused an old approval")
	}
	a.options.RebuildApprovals = []journal.Digest{updatedApproval}
	daemon.change(func(_ *fixture) {
		clear(exports)
		stoppedExports = 0
	})
	if err := a.Instance(ctx, desired, next); !errors.Is(err, ErrRecovery) {
		t.Fatalf("lost rebuild response did not interrupt reconciliation: %v", err)
	}
	daemon.change(func(_ *fixture) {
		if exports[oldImage] != 1 || exports[newImage] != 1 || stoppedExports != 0 {
			t.Fatalf("rebuild image exports = %v, stopped exports = %d", exports, stoppedExports)
		}
	})
	serveAuthoritativeOperations(daemon, "{}")
	a.options.RebuildApprovals = nil
	if err := a.Instance(ctx, desired, next); err != nil {
		t.Fatalf("rebuild did not recover from native evidence: %v", err)
	}
	if err := a.Instance(ctx, desired, next); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(f *fixture) {
		if rebuilds != 1 || f.workload.StatusCode != api.Running || f.workload.Config["volatile.base_image"] != newImage ||
			f.workload.Config["oci.entrypoint"] != "/bin/new" || f.workload.Config["user.external"] != "" ||
			f.workload.Devices["data"]["source"] != volumeName || f.volume.Name != volumeName ||
			f.workload.Devices[fileDevice]["source"] != projectionSource {
			t.Fatal("controlled replacement did not preserve the instance identity and retained attachments")
		}
		if f.workload.Config["boot.autostart"] != "true" {
			t.Fatalf("derived boot.autostart was not restored after the replacement: %v", f.workload.Config)
		}
	})
}

func fixtureImageConfig(t *testing.T, w http.ResponseWriter, config string) {
	t.Helper()
	parts := multipart.NewWriter(w)
	w.Header().Set("X-Incus-Type", "oci")
	w.Header().Set("Content-Type", parts.FormDataContentType())
	part, err := parts.CreateFormFile("metadata", "metadata.tar.gz")
	if err != nil {
		t.Error(err)
		return
	}
	zip := gzip.NewWriter(part)
	archive := tar.NewWriter(zip)
	if err := archive.WriteHeader(&tar.Header{Name: "config.json", Mode: 0644, Size: int64(len(config))}); err != nil {
		t.Error(err)
		return
	}
	if _, err := archive.Write([]byte(config)); err != nil {
		t.Error(err)
		return
	}
	if err := errors.Join(archive.Close(), zip.Close(), parts.Close()); err != nil {
		t.Error(err)
	}
}

package reconcile

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestDiskImportRecoversLostResponseAndPreservesRoot(t *testing.T) {
	a, daemon, store, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	arch := "x86_64"
	instance.Spec.Incus.Type = api.InstanceTypeVM
	instance.Spec.Incus.Architecture = &arch
	instance.Spec.Incus.Source = nil
	image := manifest.ImageSpec{Architecture: arch, Source: manifest.ImageSourceSpec{Disk: &manifest.DiskImageSource{
		URL: "https://images.example.test/disk", Format: "qcow2", Compression: "none", SHA256: strings.Repeat("a", 64),
	}}}
	const metadata, root = "metadata fixture", "disk fixture"
	fingerprint := journal.Hash([]byte(metadata + root))
	stage := t.TempDir()
	for filename, content := range map[string]string{"metadata.tar.gz": metadata, "rootfs.img": root} {
		if err := os.WriteFile(filepath.Join(stage, filename), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	preparations := 0
	a.options.PrepareDisk = func(context.Context, manifest.ImageSpec, func(context.Context) error) (string, func(), error) {
		preparations++
		return stage, nil, nil
	}
	uploads := 0
	daemon.change(func(f *fixture) {
		f.projectImages = "true"
		f.extraRoute = func(w http.ResponseWriter, req *http.Request) bool {
			switch {
			case req.URL.Path == "/1.0/images" && req.Method == http.MethodPost:
				parts, err := req.MultipartReader()
				if err != nil {
					t.Error(err)
					replyError(w, http.StatusBadRequest)
					return true
				}
				for _, expected := range []struct{ field, content string }{{"metadata", metadata}, {"rootfs.img", root}} {
					part, err := parts.NextPart()
					if err != nil {
						t.Error(err)
						replyError(w, http.StatusBadRequest)
						return true
					}
					content, err := io.ReadAll(part)
					if err != nil || part.FormName() != expected.field || string(content) != expected.content {
						t.Errorf("unexpected upload part %q = %q, %v", part.FormName(), content, err)
					}
				}
				uploads++
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return true
				}
				_ = conn.Close()
			case req.URL.Path == "/1.0/images/"+string(fingerprint) && req.Method == http.MethodGet:
				if uploads == 0 {
					replyError(w, http.StatusNotFound)
				} else {
					reply(w, http.StatusOK, api.Image{Fingerprint: string(fingerprint), Type: "virtual-machine", Architecture: arch})
				}
			default:
				return false
			}
			return true
		}
	})
	if err := a.DiskInstance(ctx, instance, rev, image); err != nil && !errors.Is(err, ErrRecovery) {
		t.Fatalf("lost response = %v", err)
	}
	a = freshApplier(t, a, store)
	if err := a.DiskInstance(ctx, instance, rev, image); err != nil {
		t.Fatal(err)
	}
	next, err := store.Activate(ctx, rev, strings.Repeat("b", 40))
	if err != nil {
		t.Fatal(err)
	}
	image.Source.Disk.SHA256 = strings.Repeat("b", 64)
	if err := a.DiskInstance(ctx, instance, next, image); !errors.Is(err, ErrImageChanged) {
		t.Fatalf("digest change = %v", err)
	}
	daemon.change(func(f *fixture) {
		if uploads != 1 || preparations != 1 || f.changeCount != 2 || f.workload == nil ||
			f.workload.StatusCode != api.Running || f.workload.Config["volatile.base_image"] != string(fingerprint) {
			t.Fatalf("uploads=%d prepares=%d writes=%d workload=%+v", uploads, preparations, f.changeCount, f.workload)
		}
	})
}

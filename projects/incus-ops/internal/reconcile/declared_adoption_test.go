package reconcile

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestDeclaredOCIAdoptionRequiresMatchingNativeImage(t *testing.T) {
	for _, lifecycle := range []string{"Persistent", "Disposable"} {
		t.Run(lifecycle, func(t *testing.T) {
			ctx := t.Context()
			a, daemon, store, rev, _ := testApplier(t)
			desired := desiredInstance()
			desired.Spec.RootLifecycle = lifecycle
			target := Adoption{Key: instanceKey, Instance: &desired}
			root, err := InstanceRootSource(desired, nil)
			if err != nil {
				t.Fatal(err)
			}
			imageKey, err := digest([]string{string(root), "x86_64"})
			if err != nil {
				t.Fatal(err)
			}
			fingerprint := strings.Repeat("e", 64)
			if err := store.RecordStagedImage(ctx, rev, imageKey, journal.Digest(fingerprint)); err != nil {
				t.Fatal(err)
			}
			incarnation := uuid.NewString()
			serveAuthoritativeOperations(daemon, "{}")
			daemon.change(func(f *fixture) {
				f.workload = &api.Instance{InstancePut: api.InstancePut{
					Architecture: "x86_64", Config: api.ConfigMap{
						"volatile.uuid": incarnation, "volatile.base_image": strings.Repeat("d", 64),
						"image.type": "oci", "limits.cpu": "1",
					},
				}, Name: name, Project: project, CreatedAt: time.Now(), Type: "container", StatusCode: api.Running}
				previous := f.intercept
				f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method == http.MethodGet && r.URL.Path == "/1.0/images/"+fingerprint {
						reply(w, http.StatusOK, api.Image{Fingerprint: fingerprint, Architecture: "x86_64", Type: "container",
							ImagePut: api.ImagePut{Properties: map[string]string{"type": "oci"}}})
						return true
					}
					return previous(w, r)
				}
			})
			if _, _, err := a.adoptDeclared(ctx, target, rev); !errors.Is(err, ErrAdoptionUnavailable) {
				t.Fatalf("mismatched root: %v", err)
			}
			daemon.change(func(f *fixture) {
				if f.changeCount != 0 {
					t.Fatal("mismatched root was modified")
				}
				f.workload.Config["volatile.base_image"] = fingerprint
			})
			entry, live, err := a.adoptDeclared(ctx, target, rev)
			if err != nil {
				t.Fatal(err)
			}
			if entry.Applied == nil || entry.Applied.RootSource != root || entry.Applied.NativeUUID != incarnation ||
				live.instance.Config["volatile.base_image"] != fingerprint || live.instance.StatusCode != api.Running {
				t.Fatal("adoption lost native instance or source identity")
			}
			daemon.change(func(f *fixture) {
				if f.changeCount != 1 {
					t.Fatalf("expected one marker write, got %d", f.changeCount)
				}
			})
			other := instanceKey
			other.Name = "other"
			daemon.change(func(f *fixture) {
				f.workload.Name = other.Name
				for key := range entry.Applied.Marker.Values() {
					delete(f.workload.Config, key)
				}
			})
			if err := a.checkInstanceAdoption(ctx, other, incarnation, journal.Marker{}); !errors.Is(err, journal.ErrOwnership) {
				t.Fatalf("already assigned incarnation was eligible for another declaration: %v", err)
			}
		})
	}
}

func TestDiskInstanceAdoptsOnlyMatchingImportedRoot(t *testing.T) {
	ctx := t.Context()
	a, daemon, store, rev, _ := testApplier(t)
	desired := desiredInstance()
	arch := "x86_64"
	desired.Spec.Incus.Type, desired.Spec.Incus.Architecture, desired.Spec.Incus.Source = api.InstanceTypeVM, &arch, nil
	image := manifest.ImageSpec{Architecture: arch, Source: manifest.ImageSourceSpec{Disk: &manifest.DiskImageSource{
		URL: "https://images.example.test/disk", Format: "qcow2", Compression: "none", SHA256: strings.Repeat("a", 64),
	}}}
	source, err := InstanceRootSource(desired, &image)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := strings.Repeat("e", 64)
	if err := store.RecordStagedImage(ctx, rev, source, journal.Digest(fingerprint)); err != nil {
		t.Fatal(err)
	}
	incarnation := uuid.NewString()
	serveAuthoritativeOperations(daemon, "{}")
	daemon.change(func(f *fixture) {
		f.projectImages = "true"
		f.workload = &api.Instance{InstancePut: api.InstancePut{
			Architecture: arch, Config: api.ConfigMap{"volatile.uuid": incarnation, "volatile.base_image": strings.Repeat("d", 64), "limits.cpu": "1"},
		}, Name: name, Project: project, CreatedAt: time.Now(), Type: string(api.InstanceTypeVM), StatusCode: api.Running}
		f.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/1.0/images/"+fingerprint || r.Method != http.MethodGet {
				return false
			}
			reply(w, http.StatusOK, api.Image{Fingerprint: fingerprint, Architecture: arch, Type: string(api.InstanceTypeVM)})
			return true
		}
	})
	if err := a.DiskInstance(ctx, desired, rev, image); !errors.Is(err, ErrAdoptionUnavailable) {
		t.Fatalf("mismatched VM root: %v", err)
	}
	daemon.change(func(f *fixture) {
		if f.changeCount != 0 {
			t.Fatal("mismatched VM modified")
		}
		f.workload.Config["volatile.base_image"] = fingerprint
	})
	if err := a.DiskInstance(ctx, desired, rev, image); err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Applied == nil || entry.Applied.RootSource != source || entry.Applied.NativeUUID != incarnation {
		t.Fatalf("VM root assignment: %+v, %v", entry.Applied, err)
	}
	daemon.change(func(f *fixture) {
		if f.changeCount != 1 || f.workload.StatusCode != api.Running {
			t.Fatal("expected only a marker write")
		}
	})
}

package reconcile

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestOCIImportFailureLeavesCreateAvailableForCorrectedRevision(t *testing.T) {
	for _, path := range []struct {
		name           string
		apply          func(*Applier, context.Context, manifest.Instance, journal.Revision) error
		power          api.StatusCode
		featuresImages string
	}{
		{name: "unbound", apply: (*Applier).Instance, power: api.Running, featuresImages: "true"},
		{name: "bound provisioning", apply: (*Applier).StageInstance, power: api.Stopped, featuresImages: "1"},
	} {
		t.Run(path.name, func(t *testing.T) {
			ctx := t.Context()
			a, daemon, store, rev, _ := testApplier(t)
			desired := desiredInstance()
			bad, good := desired.Spec.Incus.Source.Alias, "demo@sha256:"+strings.Repeat("b", 64)
			have := strings.Repeat("d", 64)
			imports := map[string]api.Operation{}
			daemon.change(func(f *fixture) {
				f.projectImages = path.featuresImages
				f.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
					switch {
					case r.URL.Path == "/1.0/images" && r.Method == http.MethodPost:
						payload := decode[api.ImagesPost](t, r)
						if payload.Source == nil || payload.Source.Protocol != "oci" || payload.Source.Mode != "pull" {
							t.Error("expected a separate native OCI import")
							replyError(w, http.StatusBadRequest)
							return true
						}
						entry, err := store.Get(ctx, instanceKey)
						if err != nil || entry.Pending != nil || entry.Applied != nil {
							t.Errorf("the instance intent already existed during image import: %+v, %v", entry, err)
						}
						id := uuid.NewString()
						result := api.Operation{ID: id, StatusCode: api.Failure, Err: "fixture registry failure"}
						if payload.Source.Alias == good {
							result = api.Operation{ID: id, StatusCode: api.Success, Metadata: map[string]any{"fingerprint": have}}
						} else if payload.Source.Alias != bad {
							t.Error("unexpected registry reference")
						}
						imports[id] = result
						reply(w, http.StatusAccepted, api.Operation{ID: id, StatusCode: api.Running})
					case strings.HasPrefix(r.URL.Path, "/1.0/operations/"):
						id := strings.TrimPrefix(r.URL.Path, "/1.0/operations/")
						op, ok := imports[id]
						if !ok {
							return false
						}
						reply(w, http.StatusOK, op)
					case r.URL.Path == "/1.0/images/"+have && r.Method == http.MethodGet:
						reply(w, http.StatusOK, api.Image{Fingerprint: have, Architecture: "x86_64", Type: "container",
							ImagePut: api.ImagePut{AutoUpdate: true, Properties: map[string]string{"type": "oci"}}})
					default:
						return false
					}
					return true
				}
			})
			if err := path.apply(a, ctx, desired, rev); !errors.Is(err, incusapi.ErrOCIImage) {
				t.Fatalf("import failure should be retryable before instance creation: %v", err)
			}
			entry, err := store.Get(ctx, instanceKey)
			if err != nil || entry.Pending != nil || entry.Applied != nil {
				t.Fatalf("image failure left an instance intent: %+v, %v", entry, err)
			}
			next, err := store.Activate(ctx, rev, strings.Repeat("b", 40))
			if err != nil {
				t.Fatal(err)
			}
			desired.Spec.Incus.Source.Alias = good
			for range 2 {
				if err := path.apply(a, ctx, desired, next); err != nil {
					t.Fatal(err)
				}
			}
			entry, err = store.Get(ctx, instanceKey)
			source, _ := digest(desired.Spec.Incus.Source)
			if err != nil || entry.Pending != nil || entry.Applied == nil || entry.Applied.RootSource != source {
				t.Fatalf("corrected revision did not settle the registry intent: %+v, %v", entry, err)
			}
			daemon.change(func(f *fixture) {
				if len(imports) != 2 || !reflect.DeepEqual(f.createdFrom, api.InstanceSource{Type: "image", Fingerprint: have}) ||
					f.workload == nil || f.workload.StatusCode != path.power {
					t.Fatalf("imports=%d, source=%+v, workload=%+v", len(imports), f.createdFrom, f.workload)
				}
			})
		})
	}
}

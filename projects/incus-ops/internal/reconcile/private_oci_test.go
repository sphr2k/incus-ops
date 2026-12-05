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

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestPrivateOCIReauthorizesBeforeReusingNativeImport(t *testing.T) {
	a, daemon, _, rev, _ := testApplier(t)
	instance := desiredInstance()
	source := instance.Spec.Incus.Source
	_, pinnedDigest, _ := strings.Cut(source.Alias, "@")
	arch := "x86_64"
	instance.Spec.Incus.Architecture = &arch
	target := policy.RegistryTarget{Project: project, Image: "test-image", Secret: "pull",
		Registry: source.Server, Repository: "demo", Digest: pinnedDigest}
	instance.Spec.RegistryTarget = &target
	const metadata, root = "metadata fixture", "OCI root fixture"
	staged := journal.Hash([]byte(metadata + root))
	stage := t.TempDir()
	for name, content := range map[string]string{"metadata.tar.gz": metadata, "rootfs.tar.gz": root} {
		if err := os.WriteFile(filepath.Join(stage, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	online, checks, uploads := 0, 0, 0
	allowed := true
	a.options.PrivateOCI = PrivateOCI{
		Check: func(_ context.Context, revision journal.Revision, actual policy.RegistryTarget) error {
			checks++
			if !allowed || actual != target || revision != rev {
				return policy.ErrRegistryCredentials
			}
			return nil
		},
		Prepare: func(ctx context.Context, _ journal.Revision, _ policy.RegistryTarget, _ string, _ journal.Digest,
			guard func(context.Context) error,
		) (string, func(), error) {
			if err := guard(ctx); err != nil {
				return "", nil, err
			}
			online++
			return stage, nil, nil
		},
	}
	op := uuid.NewString()
	daemon.change(func(f *fixture) {
		f.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.URL.Path == "/1.0/images" && r.Method == http.MethodPost:
				form, err := r.MultipartReader()
				if err != nil {
					t.Error("private image was not uploaded as split image")
					replyError(w, http.StatusBadRequest)
					return true
				}
				for _, field := range []string{"metadata", "rootfs"} {
					part, err := form.NextPart()
					if err != nil || part.FormName() != field {
						t.Errorf("missing %s part", field)
						replyError(w, http.StatusBadRequest)
						return true
					}
					_, _ = io.Copy(io.Discard, part)
				}
				uploads++
				reply(w, http.StatusAccepted, api.Operation{ID: op, StatusCode: api.Running})
			case r.URL.Path == "/1.0/images/"+string(staged):
				if uploads == 0 {
					replyError(w, http.StatusNotFound)
				} else {
					reply(w, http.StatusOK, api.Image{Fingerprint: string(staged), Architecture: arch,
						Type: "container", ImagePut: api.ImagePut{Properties: map[string]string{"type": "oci"}}})
				}
			default:
				return false
			}
			return true
		}
	})
	hash, err := digest(instance.Spec.Incus.Source)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := instance.Spec.Incus.CreatePayload(instance.Metadata.Name)
	if _, err := a.stagePrivateOCI(t.Context(), instanceKey, rev, payload.Source, hash, arch, target); err == nil || online != 0 || checks != 0 {
		t.Fatal("inherited store reached private authorization or pull")
	}
	daemon.change(func(f *fixture) { f.projectImages = "true" })
	if err := a.Instance(t.Context(), instance, rev); err != nil {
		t.Fatal(err)
	}
	otherKey := instanceKey
	otherKey.Name = "second-reference"
	got, err := a.stagePrivateOCI(t.Context(), otherKey, rev, payload.Source, hash, arch, target)
	if err != nil || got != string(staged) || online != 1 || uploads != 1 {
		t.Fatalf("cached private stage = %q, %v, pulls=%d uploads=%d", got, err, online, uploads)
	}
	daemon.change(func(f *fixture) {
		if f.createdFrom.Fingerprint != string(staged) || f.createdFrom.Server != "" {
			t.Fatal("instance create did not use only the confirmed local fingerprint")
		}
	})
	allowed = false
	if _, err := a.stagePrivateOCI(t.Context(), instanceKey, rev, payload.Source, hash, arch, target); !errors.Is(err, incusapi.ErrOCIImage) || online != 1 {
		t.Fatal("revoked private image was reused")
	}
}

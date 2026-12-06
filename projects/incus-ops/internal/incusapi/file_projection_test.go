package incusapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

func TestFileProjectionVolumeIdentity(t *testing.T) {
	owner := uuid.New()
	sum := sha256.Sum256([]byte("scrape configuration\n"))
	digest := hex.EncodeToString(sum[:])
	name := fileProjectionName(owner, digest)
	if len(name) > 64 {
		t.Fatal("generated name exceeds the Incus volume name limit")
	}

	volume := api.StorageVolume{
		Name: name, Type: "custom", ContentType: "filesystem",
		StorageVolumePut: api.StorageVolumePut{Config: map[string]string{
			fileOwnerKey: owner.String(), fileDigestKey: digest, "security.shifted": "true",
		}},
	}
	if !ownedProjection(volume, owner) {
		t.Fatal("collector did not recognize the unused volume")
	}
	if ownedProjection(volume, uuid.New()) {
		t.Fatal("collector recognized a different controller's volume")
	}
	volume.Config[fileDigestKey] = hex.EncodeToString(make([]byte, sha256.Size))
	if ownedProjection(volume, owner) {
		t.Fatal("collector accepted a name and digest mismatch")
	}
}

func TestProjectionCollectionRevalidatesBeforeDelete(t *testing.T) {
	owner := uuid.New()
	digest := strings.Repeat("a", 64)
	fingerprint := strings.Repeat("b", 64)
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	candidate := api.StorageVolume{
		Name: fileProjectionName(owner, digest), Type: "custom", ContentType: "filesystem", CreatedAt: created, UsedBy: []string{},
		StorageVolumePut: api.StorageVolumePut{Config: map[string]string{
			fileOwnerKey: owner.String(), fileDigestKey: digest, "security.shifted": "true",
		}},
	}
	for _, test := range []struct {
		name                                                                  string
		restricted, partial, replaced, referenced, snapshotted, stale, reject bool
		wantDelete, wantError                                                 bool
	}{
		{name: "eligible", wantDelete: true},
		{name: "filtered inventory", restricted: true, wantError: true},
		{name: "partial inventory", partial: true, wantError: true},
		{name: "same name replacement", replaced: true},
		{name: "new reference", referenced: true},
		{name: "snapshot", snapshotted: true},
		{name: "stale desired revision", stale: true, wantError: true},
		{name: "rejected native delete", reject: true, wantDelete: true, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var deleted atomic.Bool
			path := "/1.0/storage-pools/fixture/volumes/custom"
			conf := newTestMethodServer(t, http.MethodDelete, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", "\"fixture\"")
				switch strings.TrimSuffix(r.URL.Path, "/") {
				case "/1.0":
					reply(w, map[string]any{
						"auth": "trusted", "auth_user_method": "tls", "auth_user_name": fingerprint,
						"config": map[string]string{}, "api_extensions": []string{"projects", "storage"},
					})
				case "/1.0/certificates/" + fingerprint:
					reply(w, map[string]any{"fingerprint": fingerprint, "type": api.CertificateTypeClient, "restricted": test.restricted})
				case "/1.0/projects/" + testProject:
					reply(w, map[string]any{"name": testProject, "config": map[string]string{"features.storage.volumes": "true"}})
				case path:
					volumes := []api.StorageVolume{candidate}
					if test.partial {
						volumes = append(volumes, api.StorageVolume{})
					}
					reply(w, volumes)
				case path + "/" + candidate.Name + "/snapshots":
					snapshots := []api.StorageVolumeSnapshot{}
					if test.snapshotted {
						snapshots = append(snapshots, api.StorageVolumeSnapshot{Name: "hold"})
					}
					reply(w, snapshots)
				case path + "/" + candidate.Name:
					if r.Method == http.MethodDelete {
						deleted.Store(true)
						if test.reject {
							replyError(w, http.StatusConflict)
						} else {
							reply(w, nil)
						}
						return
					}
					current := candidate
					if test.replaced {
						current.CreatedAt = created.Add(time.Second)
					}
					if test.referenced {
						current.UsedBy = []string{"/1.0/instances/fixture"}
					}
					reply(w, current)
				default:
					t.Errorf("unexpected native request %s %s", r.Method, r.URL.Path)
					replyError(w, http.StatusNotFound)
				}
			})
			client, err := Connect(t.Context(), conf)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			writer, err := NewWriter(client)
			if err != nil {
				t.Fatal(err)
			}
			fence := func(remove func() error) error {
				if test.stale {
					return errors.New("fixture revision changed")
				}
				return remove()
			}
			result, err := writer.CollectFileProjections(t.Context(), "fixture", owner, nil, fence)
			if deleted.Load() != test.wantDelete || (err != nil) != test.wantError {
				t.Fatalf("delete dispatched=%t, result=%+v, err=%v", deleted.Load(), result, err)
			}
			if (result.Collected == 1) != (test.wantDelete && !test.wantError) {
				t.Fatalf("unexpected collection result: %+v", result)
			}
			if test.reject {
				// A later pass recomputes eligibility and keeps reporting an
				// unresolved failure if the server still rejects the delete.
				deleted.Store(false)
				result, err := writer.CollectFileProjections(t.Context(), "fixture", owner, nil, fence)
				if err == nil || !deleted.Load() || result.Collected != 0 {
					t.Fatalf("failed deletion did not retry: %+v, %v", result, err)
				}
			}
		})
	}
}

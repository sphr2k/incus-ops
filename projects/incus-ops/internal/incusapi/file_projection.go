package incusapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
)

const fileOwnerKey = "user.incus-ops.file-owner"
const fileDigestKey = "user.incus-ops.file-digest"
const fileProjectionContent = "/content"

var ErrFileProjection = errors.New("configuration file projection unavailable")

// StageFileProjection maintains immutable contents in a controller-owned
// volume. Each version is separate, so staging does not change a running mount.
func (w *Writer) StageFileProjection(ctx context.Context, pool string, owner uuid.UUID, digest string, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	if owner == uuid.Nil || digest != hex.EncodeToString(sum[:]) ||
		!w.server.HasExtension("disk_volume_subpath") || !w.server.HasExtension("file_storage_volume") {
		return "", ErrFileProjection
	}
	w.files.Lock()
	defer w.files.Unlock()
	if err := w.CheckVolumeProject(ctx); err != nil {
		return "", ErrFileProjection
	}
	name := fileProjectionName(owner, digest)
	volume, _, err := w.GetCustomVolume(ctx, pool, name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		_, createErr := w.CreateVolume(ctx, pool, api.StorageVolumesPost{
			Name: name, Type: "custom", ContentType: "filesystem",
			StorageVolumePut: api.StorageVolumePut{Config: map[string]string{
				fileOwnerKey: owner.String(), fileDigestKey: digest, "security.shifted": "true",
			}},
		})
		volume, _, err = w.GetCustomVolume(ctx, pool, name)
		if err != nil {
			return "", errors.Join(ErrFileProjection, createErr)
		}
	}
	if err != nil || volume == nil || volume.Name != name || volume.Type != "custom" ||
		volume.ContentType != "filesystem" || volume.Config[fileOwnerKey] != owner.String() ||
		volume.Config[fileDigestKey] != digest || volume.Config["security.shifted"] != "true" ||
		(volume.Project != "" && volume.Project != w.Project()) {
		return "", ErrFileProjection
	}

	const file = fileProjectionContent
	current, err := w.ReadCustomVolumeFile(ctx, pool, name, file, int64(len(data)))
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		if len(volume.UsedBy) != 0 {
			return "", ErrFileProjection
		}
		if err := w.server.WithContext(ctx).CreateStorageVolumeFile(pool, "custom", name, file, incus.InstanceFileArgs{
			Content: bytes.NewReader(data), Type: "file", Mode: 0444,
		}); err != nil {
			return "", ErrFileProjection
		}
		current, err = w.ReadCustomVolumeFile(ctx, pool, name, file, int64(len(data)))
	}
	if err != nil || !bytes.Equal(current, data) {
		return "", ErrFileProjection
	}
	return FileProjectionPath(owner, digest), nil
}

// ProjectionCollection summarizes the last attempt without exposing names or digests.
type ProjectionCollection struct {
	Protected              int
	ManagementReferenced   int
	ManagementUnreferenced int
	Desired                int
	Referenced             int
	Snapshots              int
	Changed                int
	Collected              int
}

// CollectFileProjections deletes verified artifacts in the single-writer
// namespace. Incus 7.7 checks attachments on delete but has no conditional
// volume delete. Other writers must not mutate this reserved namespace.
func (w *Writer) CollectFileProjections(ctx context.Context, pool string, owner uuid.UUID, keep map[string]bool,
	fence func(func() error) error,
) (ProjectionCollection, error) {
	var result ProjectionCollection
	if owner == uuid.Nil || fence == nil {
		return result, ErrFileProjection
	}
	w.files.Lock()
	defer w.files.Unlock()
	if !w.AuthoritativeInventory(ctx) || w.CheckVolumeProject(ctx) != nil {
		return result, ErrFileProjection
	}
	volumes, err := w.ListCustomVolumes(ctx, pool)
	if err != nil {
		return result, err
	}
	seen := make(map[string]bool, len(volumes))
	for _, volume := range volumes {
		if volume.Name == "" || seen[volume.Name] || volume.Type != "custom" || volume.UsedBy == nil ||
			(volume.Project != "" && volume.Project != w.Project()) {
			return result, ErrFileProjection
		}
		seen[volume.Name] = true
	}
	for _, candidate := range volumes {
		switch {
		case managementVolume(candidate):
			if len(candidate.UsedBy) == 0 {
				result.ManagementUnreferenced++
			} else {
				result.ManagementReferenced++
			}
		case !ownedProjection(candidate, owner):
			result.Protected++
		case keep[candidate.Name]:
			result.Desired++
		case len(candidate.UsedBy) != 0:
			result.Referenced++
		default:
			err := fence(func() error {
				return w.collectProjection(ctx, pool, owner, candidate, &result)
			})
			if err != nil {
				return result, err
			}
		}
	}
	return result, nil
}

func (w *Writer) collectProjection(ctx context.Context, pool string, owner uuid.UUID, candidate api.StorageVolume, result *ProjectionCollection) error {
	if w.CheckVolumeProject(ctx) != nil {
		return ErrFileProjection
	}
	path := "/1.0/storage-pools/" + url.PathEscape(pool) + "/volumes/custom/" + url.PathEscape(candidate.Name) + "/snapshots"
	snapshots, err := listInventory[api.StorageVolumeSnapshot](ctx, w.Client, path, true)
	if err != nil {
		return err
	}
	if len(snapshots) != 0 {
		result.Snapshots++
		return nil
	}
	current, etag, err := w.GetCustomVolume(ctx, pool, candidate.Name)
	if current == nil && api.StatusErrorCheck(err, http.StatusNotFound) {
		result.Changed++
		return nil
	}
	if err != nil || current == nil || current.UsedBy == nil || !ExactETag(etag) {
		return ErrFileProjection
	}
	if current.Name != candidate.Name || candidate.CreatedAt.IsZero() || !current.CreatedAt.Equal(candidate.CreatedAt) ||
		(current.Project != "" && current.Project != w.Project()) || !ownedProjection(*current, owner) {
		result.Changed++
		return nil
	}
	if len(current.UsedBy) != 0 {
		result.Referenced++
		return nil
	}
	if err := w.server.WithContext(ctx).DeleteStoragePoolVolume(pool, "custom", current.Name); err != nil {
		return err
	}
	result.Collected++
	return nil
}

func managementVolume(volume api.StorageVolume) bool {
	name := strings.ToLower(volume.Name)
	return volume.Config[BootstrapOwnerKey] != "" || volume.Config[BootstrapIdentityKey] != "" ||
		(strings.HasPrefix(name, "ops-") && !strings.HasPrefix(name, "ops-file-"))
}

// CheckFileProjection verifies the backing volume of a generated file mount.
func (w *Writer) CheckFileProjection(ctx context.Context, pool, source string, owner uuid.UUID) bool {
	name, found := strings.CutSuffix(source, fileProjectionContent)
	if owner == uuid.Nil || !found || !strings.HasPrefix(name, "ops-file-") || strings.Contains(name, "/") {
		return false
	}
	volume, _, err := w.GetCustomVolume(ctx, pool, name)
	return err == nil && volume != nil && volume.Name == name &&
		(volume.Project == "" || volume.Project == w.Project()) && ownedProjection(*volume, owner)
}

func ownedProjection(volume api.StorageVolume, owner uuid.UUID) bool {
	if managementVolume(volume) || volume.Config["user.incus-ops.resource-id"] != "" {
		return false
	}
	digest := volume.Config[fileDigestKey]
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size || volume.Name != fileProjectionName(owner, digest) {
		return false
	}
	return volume.Config[fileOwnerKey] == owner.String() && volume.Config["security.shifted"] == "true" &&
		volume.Type == "custom" && volume.ContentType == "filesystem"
}

// FileProjectionPath is the deterministic, read-only mount source for content
// that StageFileProjection prepares. Calculating it does not stage a volume.
func FileProjectionPath(owner uuid.UUID, digest string) string {
	return fileProjectionName(owner, digest) + fileProjectionContent
}

func fileProjectionName(owner uuid.UUID, digest string) string {
	// Incus limits storage volume names to 64 bytes.
	identity := sha256.Sum256([]byte(owner.String() + "/" + digest))
	name := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(identity[:])
	return "ops-file-" + strings.ToLower(name)
}

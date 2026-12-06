package incusapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"net/http"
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

// CollectFileProjections deletes only verified local artifacts in the
// controller's reserved namespace. Incus also checks volume attachments
// when processing the deletion.
func (w *Writer) CollectFileProjections(ctx context.Context, pool string, owner uuid.UUID, desired map[string]bool, guard func() error) error {
	if owner == uuid.Nil || guard == nil {
		return ErrFileProjection
	}
	w.files.Lock()
	defer w.files.Unlock()
	if err := w.CheckVolumeProject(ctx); err != nil {
		return ErrFileProjection
	}
	volumes, err := w.ListCustomVolumes(ctx, pool)
	if err != nil {
		return err
	}
	for _, candidate := range volumes {
		if desired[candidate.Config[fileDigestKey]] || !projectionVolume(candidate, owner) {
			continue
		}
		current, _, err := w.GetCustomVolume(ctx, pool, candidate.Name)
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			continue
		}
		if err != nil || current == nil || current.Name != candidate.Name {
			return ErrFileProjection
		}
		if desired[current.Config[fileDigestKey]] || !projectionVolume(*current, owner) ||
			(current.Project != "" && current.Project != w.Project()) {
			continue
		}
		if err := guard(); err != nil {
			return err
		}
		if err := w.server.WithContext(ctx).DeleteStoragePoolVolume(pool, "custom", current.Name); err != nil &&
			!api.StatusErrorCheck(err, http.StatusNotFound, http.StatusConflict) {
			return err
		}
	}
	return nil
}

func projectionVolume(volume api.StorageVolume, owner uuid.UUID) bool {
	digest := volume.Config[fileDigestKey]
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size || volume.Name != fileProjectionName(owner, digest) {
		return false
	}
	return volume.Config[fileOwnerKey] == owner.String() && volume.Config["security.shifted"] == "true" &&
		volume.Type == "custom" && volume.ContentType == "filesystem" && len(volume.UsedBy) == 0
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

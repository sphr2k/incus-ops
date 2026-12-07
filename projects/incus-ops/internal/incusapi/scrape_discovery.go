package incusapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/pkg/sftp"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

const scrapeOwnerKey = "user.incus-ops.scrape-discovery-owner"
const scrapeConsumerKey = "user.incus-ops.scrape-discovery-consumer"

var ErrScrapeDiscoveryVolume = errors.New("scrape discovery volume unavailable")
var ErrScrapeDiscoveryVolumeMissing = errors.New("scrape discovery volume missing")

func (w *Writer) ScrapeDiscoveryConsumers(ctx context.Context, pool string, owner uuid.UUID) ([]string, error) {
	if w.CheckVolumeProject(ctx) != nil {
		return nil, ErrScrapeDiscoveryVolume
	}
	volumes, err := w.ListCustomVolumes(ctx, pool)
	if err != nil {
		return nil, err
	}
	var consumers []string
	for i := range volumes {
		volume := &volumes[i]
		consumer := volume.Config[scrapeConsumerKey]
		if w.ownsScrapeDiscoveryVolume(volume, owner, consumer) {
			consumers = append(consumers, consumer)
		}
	}
	return consumers, nil
}

func (w *Writer) ownsScrapeDiscoveryVolume(volume *api.StorageVolume, owner uuid.UUID, consumer string) bool {
	return owner != uuid.Nil && consumer != "" && volume != nil &&
		volume.Name == manifest.ScrapeDiscoveryVolume(consumer) && volume.Type == "custom" &&
		volume.ContentType == "filesystem" && (volume.Project == "" || volume.Project == w.Project()) &&
		volume.Config[scrapeOwnerKey] == owner.String() && volume.Config[scrapeConsumerKey] == consumer &&
		volume.Config["security.shifted"] == "true"
}

func (w *Writer) VerifyScrapeDiscoveryVolume(ctx context.Context, pool string, owner uuid.UUID, consumer string) error {
	if w.CheckVolumeProject(ctx) != nil {
		return ErrScrapeDiscoveryVolume
	}
	volume, _, err := w.GetCustomVolume(ctx, pool, manifest.ScrapeDiscoveryVolume(consumer))
	if err != nil || !w.ownsScrapeDiscoveryVolume(volume, owner, consumer) {
		return ErrScrapeDiscoveryVolume
	}
	return nil
}

// PublishScrapeDiscovery atomically replaces the public file in a dedicated
// owned volume. Without create, a missing volume is reported and left absent.
func (w *Writer) PublishScrapeDiscovery(ctx context.Context, pool string, owner uuid.UUID, consumer string, data []byte, create bool) error {
	if owner == uuid.Nil || consumer == "" || !w.server.HasExtension("custom_volume_sftp") || w.CheckVolumeProject(ctx) != nil {
		return ErrScrapeDiscoveryVolume
	}
	name := manifest.ScrapeDiscoveryVolume(consumer)
	volume, _, err := w.GetCustomVolume(ctx, pool, name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		if !create {
			return ErrScrapeDiscoveryVolumeMissing
		}
		_, createErr := w.CreateVolume(ctx, pool, api.StorageVolumesPost{
			Name: name, Type: "custom", ContentType: "filesystem",
			StorageVolumePut: api.StorageVolumePut{Config: api.ConfigMap{
				scrapeOwnerKey: owner.String(), scrapeConsumerKey: consumer, "security.shifted": "true",
			}},
		})
		volume, _, err = w.GetCustomVolume(ctx, pool, name)
		if err != nil {
			return errors.Join(ErrScrapeDiscoveryVolume, createErr)
		}
	}
	if err != nil || !w.ownsScrapeDiscoveryVolume(volume, owner, consumer) {
		return ErrScrapeDiscoveryVolume
	}

	conn, err := w.server.WithContext(ctx).GetStoragePoolVolumeFileSFTPConn(pool, "custom", name)
	if err != nil {
		return ErrScrapeDiscoveryVolume
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	fs, err := sftp.NewClientPipe(conn, conn)
	if err != nil {
		return ErrScrapeDiscoveryVolume
	}
	defer func() { _ = fs.Close() }()
	return replaceDiscoveryFile(fs, "/", data)
}

func replaceDiscoveryFile(fs *sftp.Client, directory string, data []byte) error {
	if _, ok := fs.HasExtension("posix-rename@openssh.com"); !ok {
		return ErrScrapeDiscoveryVolume
	}
	destination := path.Join(directory, manifest.ScrapeDiscoveryFilename)
	info, err := fs.Lstat(destination)
	if err == nil {
		if !info.Mode().IsRegular() {
			return ErrScrapeDiscoveryVolume
		}
		if info.Size() == int64(len(data)) && info.Mode().Perm() == 0644 {
			current, err := fs.Open(destination)
			if err != nil {
				return ErrScrapeDiscoveryVolume
			}
			old, readErr := io.ReadAll(io.LimitReader(current, int64(len(data))+1))
			if errors.Join(readErr, current.Close()) != nil {
				return ErrScrapeDiscoveryVolume
			}
			if bytes.Equal(old, data) {
				return nil
			}
		}
	} else if !os.IsNotExist(err) {
		return ErrScrapeDiscoveryVolume
	}

	temp := path.Join(directory, ".targets-"+uuid.NewString())
	file, err := fs.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return ErrScrapeDiscoveryVolume
	}
	defer func() { _ = fs.Remove(temp) }()
	_, writeErr := file.Write(data)
	chmodErr := file.Chmod(0644)
	var syncErr error
	if _, ok := fs.HasExtension("fsync@openssh.com"); ok {
		syncErr = file.Sync()
	}
	if errors.Join(writeErr, chmodErr, syncErr, file.Close()) != nil || fs.PosixRename(temp, destination) != nil {
		return ErrScrapeDiscoveryVolume
	}
	return nil
}

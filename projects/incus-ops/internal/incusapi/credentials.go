package incusapi

import (
	"context"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// CredentialFile is one file of the fixed management credentials volume,
// named relative to its root (ADR-044). Its content is never logged.
type CredentialFile struct {
	Name string
	Data []byte
}

// PublishCredentials provisions the management credentials volume as bootstrap
// does and publishes the files with their final owner and mode. The volume is
// created with the deployment's owner and identity when it is missing. A file
// that already exists with other content is refused, so a retry after a partial
// copy is idempotent and a collision never overwrites a credential.
func (w *Writer) PublishCredentials(ctx context.Context, pool string, owner uuid.UUID, identity string,
	uid, gid uint32, files []CredentialFile,
) error {
	volume, err := w.BootstrapVolume(ctx, pool, manifest.CredentialsVolume, owner, identity, true)
	if err != nil {
		return err
	}
	if err := volume.Directory(ctx, "/", uid, gid, 0700); err != nil {
		return err
	}
	if err := volume.Directory(ctx, "/"+manifest.ProvidersDirectory, uid, gid, 0700); err != nil {
		return err
	}
	for _, file := range files {
		if err := volume.Publish(ctx, "/"+file.Name, uid, gid, 0400, file.Data); err != nil {
			return err
		}
	}
	return nil
}

// ReadRetainedBootstrapFile reads one file of a bootstrap volume that the
// deployment owns, whatever identity created it and whatever attributes the
// file has. It is the source of the credentials migration, which never
// changes the volume it reads. A missing file is reported as not found.
func (w *Writer) ReadRetainedBootstrapFile(ctx context.Context, pool, name string, owner uuid.UUID, file string, limit int) ([]byte, error) {
	volume, err := w.RetainedBootstrapVolume(ctx, pool, name, owner)
	if err != nil {
		return nil, err
	}
	return volume.ReadAny(ctx, file, limit)
}

// ReadAny reads a regular file of the volume without checking its attributes.
// A missing file returns the native not-found error.
func (v BootstrapVolume) ReadAny(ctx context.Context, name string, limit int) ([]byte, error) {
	if !safeBootstrapPath(name) || limit <= 0 {
		return nil, ErrBootstrapResource
	}
	body, info, err := v.stat(ctx, name)
	if body != nil {
		defer func() { _ = body.Close() }()
	}
	if err != nil {
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			return nil, err
		}
		return nil, ErrBootstrapResource
	}
	if body == nil || info == nil || info.Type != "file" {
		return nil, ErrBootstrapResource
	}
	data, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, ErrBootstrapResource
	}
	return data, nil
}

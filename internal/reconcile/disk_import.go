package reconcile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// PrepareDisk supplies a completed, read-only staging directory to the
// reconciler. The worker must have exited before the callback returns.
type PrepareDisk func(context.Context, manifest.ImageSpec, func(context.Context) error) (directory string, release func(), err error)

func (a *Applier) stageDisk(ctx context.Context, key manifest.Identity, rev journal.Revision, source journal.Digest,
	image manifest.ImageSpec, prepare PrepareDisk,
) (string, error) {
	a.diskMu.Lock()
	defer a.diskMu.Unlock()
	if err := a.authorize(ctx, key, rev); err != nil {
		return "", err
	}
	if err := a.native.CheckDiskImageProject(ctx, image.Architecture); err != nil {
		return "", err
	}
	confirmed, err := a.journal.StagedImage(ctx, source)
	if err != nil {
		return "", err
	}
	if confirmed != "" {
		err := a.native.LocalDiskImage(ctx, string(confirmed), image.Architecture)
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			if err == nil && a.options.RemoveDiskWorker != nil {
				a.options.RemoveDiskWorker(ctx, image)
			}
			return string(confirmed), err
		}
	}
	pending, err := a.journal.PendingDiskImport(ctx, source)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	if pending.Fingerprint != "" {
		found, err := a.recoverDiskImport(ctx, key, rev, source, image.Architecture, pending)
		if err != nil || found {
			if err == nil && a.options.RemoveDiskWorker != nil {
				a.options.RemoveDiskWorker(ctx, image)
			}
			return string(pending.Fingerprint), err
		}
	}
	if prepare == nil {
		return "", incusapi.ErrDiskImage
	}
	directory, release, err := prepare(ctx, image, func(ctx context.Context) error {
		return a.authorize(ctx, key, rev)
	})
	if release != nil {
		defer release()
	}
	if err != nil {
		return "", incusapi.ErrDiskImage
	}
	meta, err := os.Open(filepath.Join(directory, "metadata.tar.gz"))
	if err != nil {
		return "", incusapi.ErrDiskImage
	}
	defer func() { _ = meta.Close() }()
	root, err := os.Open(filepath.Join(directory, "rootfs.img"))
	if err != nil {
		return "", incusapi.ErrDiskImage
	}
	defer func() { _ = root.Close() }()
	fingerprint, err := diskFingerprint(meta, root)
	if err != nil {
		return "", err
	}
	if err := a.authorize(ctx, key, rev); err != nil {
		return "", err
	}
	if err := a.journal.ReserveDiskImport(ctx, rev, source, fingerprint); err != nil {
		return "", err
	}
	pending = journal.DiskImport{Fingerprint: fingerprint}
	found, err := a.recoverDiskImport(ctx, key, rev, source, image.Architecture, pending)
	if err != nil || found {
		return string(fingerprint), err
	}
	id, err := a.journal.SubmitDiskImport(ctx, rev, source, fingerprint, func(ctx context.Context) (uuid.UUID, error) {
		if err := a.authorize(ctx, key, rev); err != nil {
			return uuid.Nil, errors.Join(journal.ErrNotSubmitted, err)
		}
		if err := a.native.CheckDiskImageProject(ctx, image.Architecture); err != nil {
			return uuid.Nil, errors.Join(journal.ErrNotSubmitted, err)
		}
		return a.native.SubmitDiskImage(ctx, meta, root)
	})
	if err != nil {
		return "", err
	}
	pending.Operation = id
	found, err = a.recoverDiskImport(ctx, key, rev, source, image.Architecture, pending)
	if err != nil {
		return "", err
	}
	if !found {
		return "", incusapi.ErrDiskImage
	}
	return string(fingerprint), nil
}

func (a *Applier) recoverDiskImport(ctx context.Context, key manifest.Identity, rev journal.Revision, source journal.Digest,
	arch string, pending journal.DiskImport,
) (bool, error) {
	fingerprint := string(pending.Fingerprint)
	err := a.native.LocalDiskImage(ctx, fingerprint, arch)
	if api.StatusErrorCheck(err, http.StatusNotFound) && pending.Operation != uuid.Nil {
		_, waitErr := a.native.WaitOperation(ctx, pending.Operation)
		if waitErr != nil && !api.StatusErrorCheck(waitErr, http.StatusNotFound) {
			return false, ErrRecovery
		}
		err = a.native.LocalDiskImage(ctx, fingerprint, arch)
	}
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		// Incus enforces uniqueness of the content fingerprint. A retry of
		// these exact bytes can race an unrecorded upload without replacing it.
		return false, nil
	}
	if err != nil {
		return false, incusapi.ErrDiskImage
	}
	if err := a.authorize(ctx, key, rev); err != nil {
		return false, err
	}
	return true, a.journal.ConfirmDiskImport(ctx, rev, source, pending.Fingerprint)
}

func diskFingerprint(meta, root io.ReadSeeker) (journal.Digest, error) {
	hash := sha256.New()
	for index, file := range []io.ReadSeeker{meta, root} {
		limit := int64(1 << 20)
		if index == 1 {
			limit = 8 << 30
		}
		size, err := io.Copy(hash, io.LimitReader(file, limit+1))
		if err != nil || size == 0 || size > limit {
			return "", incusapi.ErrDiskImage
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return "", incusapi.ErrDiskImage
		}
	}
	return journal.Digest(hex.EncodeToString(hash.Sum(nil))), nil
}

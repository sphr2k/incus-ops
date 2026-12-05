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
	artifact := stagedArtifact{
		root:  "rootfs.img",
		check: func(ctx context.Context) error { return a.native.CheckDiskImageProject(ctx, image.Architecture) },
		verify: func(ctx context.Context, fingerprint string) error {
			return a.native.LocalDiskImage(ctx, fingerprint, image.Architecture)
		},
		submit: a.native.SubmitDiskImage,
	}
	if prepare != nil {
		artifact.prepare = func(ctx context.Context, guard func(context.Context) error) (string, func(), error) {
			return prepare(ctx, image, guard)
		}
	}
	if a.options.RemoveDiskWorker != nil {
		artifact.cleanup = func(ctx context.Context) { a.options.RemoveDiskWorker(ctx, image) }
	}
	return a.stageArtifact(ctx, key, rev, source, artifact)
}

type stagedArtifact struct {
	root    string
	check   func(context.Context) error
	verify  func(context.Context, string) error
	submit  func(context.Context, io.Reader, io.Reader) (uuid.UUID, error)
	prepare func(context.Context, func(context.Context) error) (string, func(), error)
	cleanup func(context.Context)
}

func (a *Applier) stageArtifact(ctx context.Context, key manifest.Identity, rev journal.Revision, source journal.Digest,
	artifact stagedArtifact,
) (string, error) {
	a.diskMu.Lock()
	defer a.diskMu.Unlock()
	if err := a.authorize(ctx, key, rev); err != nil {
		return "", err
	}
	if err := artifact.check(ctx); err != nil {
		return "", err
	}
	confirmed, err := a.journal.StagedImage(ctx, source)
	if err != nil {
		return "", err
	}
	if confirmed != "" {
		err := artifact.verify(ctx, string(confirmed))
		if !api.StatusErrorCheck(err, http.StatusNotFound) {
			if err == nil && artifact.cleanup != nil {
				artifact.cleanup(ctx)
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
		found, err := a.recoverArtifact(ctx, key, rev, source, artifact.verify, pending)
		if err != nil || found {
			if err == nil && artifact.cleanup != nil {
				artifact.cleanup(ctx)
			}
			return string(pending.Fingerprint), err
		}
	}
	if artifact.prepare == nil {
		return "", incusapi.ErrDiskImage
	}
	directory, release, err := artifact.prepare(ctx, func(ctx context.Context) error {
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
	root, err := os.Open(filepath.Join(directory, artifact.root))
	if err != nil {
		return "", incusapi.ErrDiskImage
	}
	defer func() { _ = root.Close() }()
	fingerprint, err := artifactFingerprint(meta, root)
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
	found, err := a.recoverArtifact(ctx, key, rev, source, artifact.verify, pending)
	if err != nil || found {
		return string(fingerprint), err
	}
	id, err := a.journal.SubmitDiskImport(ctx, rev, source, fingerprint, func(ctx context.Context) (uuid.UUID, error) {
		if err := a.authorize(ctx, key, rev); err != nil {
			return uuid.Nil, errors.Join(journal.ErrNotSubmitted, err)
		}
		if err := artifact.check(ctx); err != nil {
			return uuid.Nil, errors.Join(journal.ErrNotSubmitted, err)
		}
		return artifact.submit(ctx, meta, root)
	})
	if err != nil {
		return "", err
	}
	pending.Operation = id
	found, err = a.recoverArtifact(ctx, key, rev, source, artifact.verify, pending)
	if err != nil {
		return "", err
	}
	if !found {
		return "", incusapi.ErrDiskImage
	}
	return string(fingerprint), nil
}

func (a *Applier) recoverArtifact(ctx context.Context, key manifest.Identity, rev journal.Revision, source journal.Digest,
	verify func(context.Context, string) error, pending journal.DiskImport,
) (bool, error) {
	fingerprint := string(pending.Fingerprint)
	err := verify(ctx, fingerprint)
	if api.StatusErrorCheck(err, http.StatusNotFound) && pending.Operation != uuid.Nil {
		_, waitErr := a.native.WaitOperation(ctx, pending.Operation)
		if waitErr != nil && !api.StatusErrorCheck(waitErr, http.StatusNotFound) {
			return false, ErrRecovery
		}
		err = verify(ctx, fingerprint)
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

func artifactFingerprint(meta, root io.ReadSeeker) (journal.Digest, error) {
	hash := sha256.New()
	for index, file := range []io.ReadSeeker{meta, root} {
		limit := int64(8 << 20)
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

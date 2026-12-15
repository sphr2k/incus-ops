package reconcile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	if artifact.prepare == nil {
		return "", fmt.Errorf("%w: no disk worker is configured", incusapi.ErrDiskImage)
	}
	directory, release, err := artifact.prepare(ctx, func(ctx context.Context) error {
		return a.authorize(ctx, key, rev)
	})
	if release != nil {
		defer release()
	}
	if err != nil {
		return "", fmt.Errorf("%w: preparing the artifact: %w", incusapi.ErrDiskImage, err)
	}
	meta, err := os.Open(filepath.Join(directory, "metadata.tar.gz"))
	if err != nil {
		return "", fmt.Errorf("%w: opening the metadata: %w", incusapi.ErrDiskImage, err)
	}
	defer func() { _ = meta.Close() }()
	root, err := os.Open(filepath.Join(directory, artifact.root))
	if err != nil {
		return "", fmt.Errorf("%w: opening the root file: %w", incusapi.ErrDiskImage, err)
	}
	defer func() { _ = root.Close() }()
	fingerprint, err := artifactFingerprint(meta, root)
	if err != nil {
		return "", err
	}
	if err := a.authorize(ctx, key, rev); err != nil {
		return "", err
	}
	// Incus deduplicates imports by fingerprint, including after a lost response.
	err = artifact.verify(ctx, string(fingerprint))
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		var op uuid.UUID
		err = a.journal.WithActiveRevision(ctx, rev, func() error {
			if err := a.guard(ctx, key, rev); err != nil {
				return err
			}
			if err := artifact.check(ctx); err != nil {
				return err
			}
			var submitErr error
			op, submitErr = artifact.submit(ctx, meta, root)
			if submitErr != nil && artifact.verify(ctx, string(fingerprint)) != nil {
				return ErrRecovery
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		verifyErr := artifact.verify(ctx, string(fingerprint))
		if op != uuid.Nil && api.StatusErrorCheck(verifyErr, http.StatusNotFound) {
			_, err = a.native.WaitOperation(ctx, op)
			verifyErr = artifact.verify(ctx, string(fingerprint))
		}
		if verifyErr != nil {
			return "", errors.Join(ErrRecovery, err, verifyErr)
		}
	} else if err != nil {
		return "", err
	}
	if err := a.authorize(ctx, key, rev); err != nil {
		return "", err
	}
	if err := a.journal.RecordStagedImage(ctx, rev, source, fingerprint); err != nil {
		return "", err
	}
	return string(fingerprint), nil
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
			return "", fmt.Errorf("%w: artifact file %d has size %d (limit %d): %w", incusapi.ErrDiskImage, index, size, limit, err)
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return "", fmt.Errorf("%w: rewinding artifact file %d: %w", incusapi.ErrDiskImage, index, err)
		}
	}
	return journal.Digest(hex.EncodeToString(hash.Sum(nil))), nil
}

package incusapi

import (
	"context"
	"errors"
	"io"
	"slices"

	"github.com/google/uuid"
	incus "github.com/lxc/incus/v7/client"
	"github.com/lxc/incus/v7/shared/api"
)

var ErrDiskImage = errors.New("could not verify native VM image")

// CheckDiskImageProject rejects inherited image stores and architectures the
// server cannot run before a staged artifact is uploaded.
func (w *Writer) CheckDiskImageProject(ctx context.Context, architecture string) error {
	local, err := w.ProjectImages(ctx)
	if err != nil || !local || !slices.Contains(w.architectures, architecture) {
		return ErrDiskImage
	}
	return nil
}

// LocalDiskImage verifies the exact fingerprint in the effective image store.
func (w *Writer) LocalDiskImage(ctx context.Context, fingerprint, architecture string) error {
	if !ociFingerprint.MatchString(fingerprint) {
		return ErrDiskImage
	}
	image, _, err := w.server.WithContext(ctx).GetImage(fingerprint)
	if err != nil {
		return err
	}
	if image == nil || image.Fingerprint != fingerprint || image.Type != string(api.InstanceTypeVM) ||
		image.Architecture != architecture || image.Public || image.AutoUpdate {
		return ErrDiskImage
	}
	return nil
}

// SubmitDiskImage submits a private split VM image. Callers must reserve its
// computed fingerprint in the journal before calling this method.
func (w *Writer) SubmitDiskImage(ctx context.Context, metadata, root io.Reader) (uuid.UUID, error) {
	return w.submitSplitImage(ctx, metadata, root, "rootfs.img", api.InstanceTypeVM)
}

func (w *Writer) SubmitOCIImage(ctx context.Context, metadata, root io.Reader) (uuid.UUID, error) {
	return w.submitSplitImage(ctx, metadata, root, "rootfs.tar.gz", api.InstanceTypeContainer)
}

func (w *Writer) submitSplitImage(ctx context.Context, metadata, root io.Reader, filename string, kind api.InstanceType) (uuid.UUID, error) {
	return operationID(w.server.WithContext(ctx).CreateImage(api.ImagesPost{}, &incus.ImageCreateArgs{
		MetaFile: metadata, MetaName: "metadata.tar.gz",
		RootfsFile: root, RootfsName: filename,
		Type: string(kind),
	}))
}

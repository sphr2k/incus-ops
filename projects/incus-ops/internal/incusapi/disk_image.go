package incusapi

import (
	"context"
	"errors"
	"fmt"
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
	switch {
	case err != nil:
		return fmt.Errorf("%w: reading the project image store: %w", ErrDiskImage, err)
	case !local:
		return fmt.Errorf("%w: the project does not have its own image store", ErrDiskImage)
	case !slices.Contains(w.architectures, architecture):
		return fmt.Errorf("%w: architecture %q is not served by this member", ErrDiskImage, architecture)
	}
	return nil
}

// LocalDiskImage verifies the exact fingerprint in the effective image store.
func (w *Writer) LocalDiskImage(ctx context.Context, fingerprint, architecture string) error {
	if !ociFingerprint.MatchString(fingerprint) {
		return fmt.Errorf("%w: malformed fingerprint", ErrDiskImage)
	}
	image, _, err := w.server.WithContext(ctx).GetImage(fingerprint)
	if err != nil {
		return err
	}
	switch {
	case image == nil || image.Fingerprint != fingerprint:
		return fmt.Errorf("%w: the store returned another image", ErrDiskImage)
	case image.Type != string(api.InstanceTypeVM):
		return fmt.Errorf("%w: image type %q is not a virtual machine", ErrDiskImage, image.Type)
	case image.Architecture != architecture:
		return fmt.Errorf("%w: image architecture %q differs from %q", ErrDiskImage, image.Architecture, architecture)
	case image.Public || image.AutoUpdate:
		return fmt.Errorf("%w: image is public or auto-updating", ErrDiskImage)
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

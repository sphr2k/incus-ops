package incusapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"
)

var (
	ErrOCIImage         = errors.New("could not resolve a verified local native OCI image")
	ErrRebuildSnapshots = errors.New("instance snapshots block root replacement")
)

// CheckRebuild confirms that this project can see the snapshot inventory and
// that the pinned daemon implements the native root replacement endpoint.
// Member-scoped writers already target the pinned member; rebuild is allowed
// only for instances that inventory proves live on that member.
func (w *Writer) CheckRebuild(ctx context.Context, name string) error {
	if err := w.checkInstanceMember(ctx, name); err != nil {
		return err
	}
	client := w.server.WithContext(ctx)
	if !client.HasExtension("instances_rebuild") {
		return ErrUnsafeMutation
	}
	snapshots, err := client.GetInstanceSnapshotNames(name)
	if err != nil {
		return err
	}
	if len(snapshots) != 0 {
		return ErrRebuildSnapshots
	}
	return nil
}

// ProjectImages reports whether image creation targets the selected project.
func (w *Writer) ProjectImages(ctx context.Context) (bool, error) {
	if w.Project() == api.ProjectDefaultName {
		return true, nil
	}
	project, err := w.GetProject(ctx)
	if err != nil || project == nil || project.Name != w.Project() {
		return false, ErrOCIImage
	}
	return util.IsTrue(project.Config["features.images"]), nil
}

// LocalOCIImage identifies an already imported image by its native fingerprint.
// If no architecture was requested, accept the architecture selected by the
// native importer as long as the server supports it. Root replacement also
// requires a private image without automatic updates.
func (w *Writer) LocalOCIImage(ctx context.Context, fingerprint, architecture string, replacement bool) error {
	if !ociFingerprint.MatchString(fingerprint) || (replacement && architecture == "") {
		return ErrOCIImage
	}
	image, _, err := w.server.WithContext(ctx).GetImage(fingerprint)
	if err != nil {
		return err
	}
	if image == nil || image.Fingerprint != fingerprint ||
		image.Type != string(api.InstanceTypeContainer) || image.Properties["type"] != "oci" ||
		(replacement && (image.Public || image.AutoUpdate)) {
		return ErrOCIImage
	}
	if architecture != "" && image.Architecture != architecture ||
		architecture == "" && !slices.Contains(w.architectures, image.Architecture) {
		return fmt.Errorf("%w: the imported image is %s, declared %q, server supports %v",
			ErrOCIImage, image.Architecture, architecture, w.architectures)
	}
	return nil
}

// ImportOCIImage imports an immutable registry reference without modifying any
// instance. The operation must report a native OCI image in the same project.
func (w *Writer) ImportOCIImage(ctx context.Context, source api.InstanceSource, architecture string, replacement bool) (string, error) {
	registry, err := url.Parse(source.Server)
	name, digest, pinned := strings.Cut(source.Alias, "@sha256:")
	if err != nil || registry.Scheme != "https" || registry.Hostname() == "" || registry.User != nil ||
		registry.RawQuery != "" || registry.ForceQuery || registry.Fragment != "" ||
		source.Type != "image" || source.Protocol != "oci" || !pinned || name == "" || strings.Contains(name, "@") || !ociFingerprint.MatchString(digest) {
		return "", ErrUnsafeMutation
	}
	if local, err := w.ProjectImages(ctx); err != nil || !local {
		return "", fmt.Errorf("%w: the project does not keep its own images (features.images)", ErrOCIImage)
	}
	request := api.ImagesPost{Source: &api.ImagesPostSource{
		Mode: "pull", Type: "image", ImageSource: api.ImageSource{
			Alias: source.Alias, Protocol: "oci", Server: source.Server, ImageType: string(api.InstanceTypeContainer),
		},
	}}
	// A member far from the database leader records an import slowly.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// Incus imports on the member that receives the request and ignores the
	// target. Through another member the image would have that member's
	// architecture, so the scoped member imports at its own address.
	importer, read := w.server.WithContext(ctx), w.Operation
	if w.memberURL != "" {
		own, err := w.dialAt(ctx, w.memberURL)
		if err != nil {
			return "", fmt.Errorf("%w: the member's own address is unreachable: %w", ErrOCIImage, err)
		}
		defer own.Disconnect()
		importer = own.WithContext(ctx)
		read = func(ctx context.Context, id uuid.UUID) (*api.Operation, error) {
			op, _, err := own.WithContext(ctx).GetOperation(id.String())
			return op, err
		}
	}
	id, err := operationID(importer.CreateImage(request, nil))
	if err != nil {
		return "", fmt.Errorf("%w: the import was not accepted: %w", ErrOCIImage, err)
	}
	op, err := waitOperation(ctx, id, read)
	if err != nil {
		return "", fmt.Errorf("%w: waiting for the import: %w", ErrOCIImage, err)
	}
	if op.StatusCode != api.Success {
		return "", fmt.Errorf("%w: the import ended as %s: %s", ErrOCIImage, op.Status, op.Err)
	}
	fingerprint, _ := op.Metadata["fingerprint"].(string)
	if err := w.LocalOCIImage(ctx, fingerprint, architecture, replacement); err != nil {
		if errors.Is(err, ErrOCIImage) {
			return "", err
		}
		return "", fmt.Errorf("%w: reading the imported image: %w", ErrOCIImage, err)
	}
	return fingerprint, nil
}

// RebuildInstance dispatches the native root replacement against a local image.
// The reconciler supplies authorization and freshly verified ownership, since
// Incus 7.7 does not offer a conditional rebuild endpoint.
func (w *Writer) RebuildInstance(ctx context.Context, name, fingerprint, architecture string) (uuid.UUID, error) {
	if err := w.CheckRebuild(ctx, name); err != nil {
		return uuid.Nil, errors.Join(ErrNotDispatched, err)
	}
	if err := w.LocalOCIImage(ctx, fingerprint, architecture, true); err != nil {
		return uuid.Nil, errors.Join(ErrNotDispatched, err)
	}
	return operationID(w.server.WithContext(ctx).RebuildInstance(name, api.InstanceRebuildPost{
		Source: api.InstanceSource{Type: "image", Fingerprint: fingerprint},
	}))
}

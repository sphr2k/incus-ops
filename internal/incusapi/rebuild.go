package incusapi

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

var (
	ErrOCIImage         = errors.New("could not resolve a private, local native OCI image")
	ErrRebuildSnapshots = errors.New("instance snapshots block root replacement")
)

// CheckRebuild confirms that this project can see the snapshot inventory and
// that the pinned daemon implements the native root replacement endpoint.
func (w *Writer) CheckRebuild(ctx context.Context, name string) error {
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

// LocalOCIImage identifies an already imported image by its native fingerprint.
func (w *Writer) LocalOCIImage(ctx context.Context, fingerprint, architecture string) error {
	if !ociFingerprint.MatchString(fingerprint) || architecture == "" {
		return ErrOCIImage
	}
	image, _, err := w.server.WithContext(ctx).GetImage(fingerprint)
	if err != nil {
		return err
	}
	if image == nil || image.Fingerprint != fingerprint || image.Architecture != architecture ||
		image.Type != string(api.InstanceTypeContainer) || image.Public || image.AutoUpdate || image.Properties["type"] != "oci" {
		return ErrOCIImage
	}
	return nil
}

// ImportOCIImage imports an immutable registry reference without modifying any
// instance. The operation must report a native OCI image in the same project.
func (w *Writer) ImportOCIImage(ctx context.Context, source api.InstanceSource, architecture string) (string, error) {
	registry, err := url.Parse(source.Server)
	name, digest, pinned := strings.Cut(source.Alias, "@sha256:")
	if err != nil || registry.Scheme != "https" || registry.Hostname() == "" || registry.User != nil ||
		registry.RawQuery != "" || registry.ForceQuery || registry.Fragment != "" ||
		source.Type != "image" || source.Protocol != "oci" || !pinned || name == "" || strings.Contains(name, "@") || !ociFingerprint.MatchString(digest) {
		return "", ErrUnsafeMutation
	}
	if w.Project() != api.ProjectDefaultName {
		project, err := w.GetProject(ctx)
		if err != nil || project == nil || project.Name != w.Project() || project.Config["features.images"] != "true" {
			return "", ErrOCIImage
		}
	}
	request := api.ImagesPost{Source: &api.ImagesPostSource{
		Mode: "pull", Type: "image", ImageSource: api.ImageSource{
			Alias: source.Alias, Protocol: "oci", Server: source.Server, ImageType: string(api.InstanceTypeContainer),
		},
	}}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	op, err := w.server.WithContext(ctx).CreateImage(request, nil)
	if err != nil || op == nil || op.WaitContext(ctx) != nil {
		return "", ErrOCIImage
	}
	fingerprint, _ := op.Get().Metadata["fingerprint"].(string)
	if err := w.LocalOCIImage(ctx, fingerprint, architecture); err != nil {
		return "", ErrOCIImage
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
	if err := w.LocalOCIImage(ctx, fingerprint, architecture); err != nil {
		return uuid.Nil, errors.Join(ErrNotDispatched, err)
	}
	return operationID(w.server.WithContext(ctx).RebuildInstance(name, api.InstanceRebuildPost{
		Source: api.InstanceSource{Type: "image", Fingerprint: fingerprint},
	}))
}

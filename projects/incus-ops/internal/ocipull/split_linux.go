//go:build linux

package ocipull

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/opencontainers/image-spec/specs-go/v1"
	runtime "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/opencontainers/umoci"
	"github.com/opencontainers/umoci/oci/cas/dir"
	"github.com/opencontainers/umoci/oci/casext"
	"github.com/opencontainers/umoci/oci/casext/blobcompress"
	"github.com/opencontainers/umoci/oci/casext/mediatype"
	"github.com/opencontainers/umoci/oci/layer"
)

const maxUnpackedBytes = 4 << 30

// PrepareSplit converts a verified layout into the same split format Incus
// 7.7 uses for native OCI images. Run inside a separate unprivileged
// container: extraction preserves image UIDs, GIDs and extended attributes.
func PrepareSplit(ctx context.Context, layout, staging, architecture string) error {
	engine, err := dir.Open(layout)
	if err != nil {
		return ErrPull
	}
	defer func() { _ = engine.Close() }()
	store := casext.NewEngine(engine)
	references, err := store.ResolveReference(ctx, LayoutTag)
	if err != nil || len(references) != 1 {
		return ErrPull
	}
	config, err := checkLayout(ctx, store, references[0].Descriptor(), architecture)
	if err != nil {
		return ErrPull
	}
	output, err := os.MkdirTemp(staging, "oci-preparation-")
	if err != nil {
		return ErrPull
	}
	defer func() { _ = os.RemoveAll(output) }()
	bundle := filepath.Join(output, "bundle")
	if err := umoci.Unpack(store, LayoutTag, bundle, layer.UnpackOptions{
		KeepDirlinks: true, AfterLayerUnpack: func(v1.Manifest, v1.Descriptor) error { return ctx.Err() },
	}); err != nil {
		return ErrPull
	}
	runtimeConfig, err := readRuntimeConfig(filepath.Join(bundle, "config.json"), config)
	if err != nil {
		return ErrPull
	}
	result := filepath.Join(output, "result")
	if err := os.Mkdir(result, 0700); err != nil {
		return ErrPull
	}
	metadata, err := json.Marshal(struct {
		Architecture string            `json:"architecture"`
		CreationDate int64             `json:"creation_date"`
		Properties   map[string]string `json:"properties"`
	}{architecture, 1, imageProperties(config)})
	if err != nil || writeOCIMetadata(filepath.Join(result, "metadata.tar.gz"), metadata, runtimeConfig) != nil {
		return ErrPull
	}
	epoch := time.Unix(1, 0).UTC()
	root := layer.GenerateInsertLayer(filepath.Join(bundle, "rootfs"), ".", false, &layer.RepackOptions{SourceDateEpoch: &epoch})
	defer func() { _ = root.Close() }()
	if err := writeCompressedRoot(ctx, filepath.Join(result, "rootfs.tar.gz"), root); err != nil {
		return ErrPull
	}
	return os.Rename(result, filepath.Join(staging, "result"))
}

func checkLayout(ctx context.Context, store casext.Engine, descriptor v1.Descriptor, architecture string) (v1.Image, error) {
	platform, valid := platformFor(architecture)
	if !valid || descriptor.MediaType != v1.MediaTypeImageManifest || descriptor.Size > maxMetadataBytes {
		return v1.Image{}, ErrPull
	}
	manifestBlob, err := store.FromDescriptor(ctx, descriptor)
	if err != nil {
		return v1.Image{}, ErrPull
	}
	defer func() { _ = manifestBlob.Close() }()
	manifest, ok := manifestBlob.Data.(v1.Manifest)
	if !ok || manifest.Config.MediaType != v1.MediaTypeImageConfig || manifest.Config.Size > maxMetadataBytes ||
		len(manifest.Layers) > 128 {
		return v1.Image{}, ErrPull
	}
	configBlob, err := store.FromDescriptor(ctx, manifest.Config)
	if err != nil {
		return v1.Image{}, ErrPull
	}
	defer func() { _ = configBlob.Close() }()
	config, ok := configBlob.Data.(v1.Image)
	if !ok || config.OS != platform.OS || config.Architecture != platform.Architecture ||
		(platform.Variant != "" && config.Variant != "" && config.Variant != platform.Variant) {
		return v1.Image{}, ErrPull
	}
	budget := int64(maxUnpackedBytes)
	for _, layer := range manifest.Layers {
		size, err := verifyLayer(ctx, store, layer, budget)
		if err != nil {
			return v1.Image{}, ErrPull
		}
		budget -= size
	}
	return config, nil
}

func verifyLayer(ctx context.Context, store casext.Engine, descriptor v1.Descriptor, budget int64) (int64, error) {
	if descriptor.Size <= 0 || descriptor.Size > maxLayoutBytes ||
		!slices.Contains([]string{v1.MediaTypeImageLayer, v1.MediaTypeImageLayerGzip, v1.MediaTypeImageLayerZstd}, descriptor.MediaType) {
		return 0, ErrPull
	}
	blob, err := store.FromDescriptor(ctx, descriptor)
	if err != nil {
		return 0, ErrPull
	}
	defer func() { _ = blob.Close() }()
	stream, ok := blob.Data.(io.Reader)
	_, compression := mediatype.SplitMediaTypeSuffix(descriptor.MediaType)
	algorithm := blobcompress.GetAlgorithm(compression)
	if !ok || algorithm == nil {
		return 0, ErrPull
	}
	unpacked, err := algorithm.Decompress(stream)
	if err != nil {
		return 0, ErrPull
	}
	defer func() { _ = unpacked.Close() }()
	limited := &io.LimitedReader{R: cancelReader{ctx, unpacked}, N: budget + 1}
	tars := tar.NewReader(limited)
	for {
		header, err := tars.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || header.Size < 0 || header.Size > limited.N || limited.N <= 4096 ||
			header.Typeflag == tar.TypeBlock || header.Typeflag == tar.TypeChar || header.Typeflag == tar.TypeFifo ||
			len(header.PAXRecords["GNU.sparse.map"]) != 0 {
			return 0, ErrPull
		}
		limited.N -= 4096
	}
	if _, err := io.Copy(io.Discard, limited); err != nil || limited.N <= 0 {
		return 0, ErrPull
	}
	return budget + 1 - limited.N, nil
}

func readRuntimeConfig(path string, image v1.Image) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, ErrPull
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxMetadataBytes+1))
	var spec runtime.Spec
	if err != nil || len(data) > maxMetadataBytes || json.Unmarshal(data, &spec) != nil || spec.Process == nil {
		return nil, ErrPull
	}
	volumes := make(map[string]bool, len(image.Config.Volumes))
	for volume := range image.Config.Volumes {
		volumes[filepath.Clean(volume)] = true
	}
	spec.Mounts = slices.DeleteFunc(spec.Mounts, func(mount runtime.Mount) bool {
		return mount.Type == "tmpfs" && volumes[filepath.Clean(mount.Destination)]
	})
	return json.Marshal(spec)
}

func imageProperties(image v1.Image) map[string]string {
	properties := map[string]string{"type": "oci"}
	for key, value := range image.Config.Labels {
		if suffix, exists := strings.CutPrefix(key, "org.opencontainers.image."); exists && suffix != "" {
			properties["oci."+suffix] = value
		}
	}
	return properties
}

func writeOCIMetadata(path string, metadata, config []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	compressed := gzip.NewWriter(file)
	archive := tar.NewWriter(compressed)
	for _, item := range []struct {
		name string
		data []byte
	}{{"metadata.yaml", metadata}, {"config.json", config}} {
		if err = archive.WriteHeader(&tar.Header{Name: item.name, Mode: 0644, Size: int64(len(item.data))}); err != nil {
			break
		}
		if _, err = archive.Write(item.data); err != nil {
			break
		}
	}
	return errors.Join(err, archive.Close(), compressed.Close(), file.Close())
}

func writeCompressedRoot(ctx context.Context, path string, input io.Reader) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	compressed := gzip.NewWriter(file)
	count, err := io.Copy(compressed, io.LimitReader(cancelReader{ctx, input}, maxUnpackedBytes+1))
	if count > maxUnpackedBytes {
		err = ErrPull
	}
	return errors.Join(err, compressed.Close(), file.Close())
}

type cancelReader struct {
	ctx    context.Context
	source io.Reader
}

func (r cancelReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.source.Read(buffer)
}

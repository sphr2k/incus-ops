//go:build linux

package ocipull

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

func TestPrepareSplitPreservesImageFilesAndEntrypoint(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("image extraction requires root inside a disposable test environment")
	}
	var data bytes.Buffer
	layerWriter := tar.NewWriter(&data)
	content := "synthetic fixture"
	if err := layerWriter.WriteHeader(&tar.Header{Name: "app", Mode: 0755, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(layerWriter, content); err != nil {
		t.Fatal(err)
	}
	if err := layerWriter.Close(); err != nil {
		t.Fatal(err)
	}
	imageLayer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data.Bytes())), nil
	}, tarball.WithMediaType(types.OCILayer))
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, imageLayer)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Architecture, cfg.OS = "amd64", "linux"
	cfg.Config.Entrypoint = []string{"/app"}
	img, err = mutate.ConfigFile(img, cfg)
	if err != nil {
		t.Fatal(err)
	}
	img = mutate.ConfigMediaType(mutate.MediaType(img, types.OCIManifestSchema1), types.OCIConfigJSON)
	dir := t.TempDir()
	store, err := layout.Write(dir, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendImage(img, layout.WithAnnotations(map[string]string{"org.opencontainers.image.ref.name": LayoutTag})); err != nil {
		t.Fatal(err)
	}
	stage := t.TempDir()
	if err := PrepareSplit(t.Context(), dir, stage, "x86_64"); err != nil {
		t.Fatal(err)
	}
	checkTarContents(t, filepath.Join(stage, "result", "rootfs.tar.gz"), "app", content)
	checkTarContents(t, filepath.Join(stage, "result", "metadata.tar.gz"), "config.json", `"args":["/app"]`)
}

func checkTarContents(t *testing.T, path, name, expected string) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gz.Close() }()
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		if filepath.Clean(header.Name) != name {
			continue
		}
		data, err := io.ReadAll(reader)
		if err != nil || !bytes.Contains(data, []byte(expected)) {
			t.Fatalf("wrong content at %s: %v", name, err)
		}
		return
	}
}

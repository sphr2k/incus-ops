package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"go.yaml.in/yaml/v4"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func renderDirectory(path string) ([][]byte, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, errors.New("unable to open deployment directory")
	}
	defer func() { _ = root.Close() }()
	files := make([]manifest.SourceFile, 0)
	remaining := manifest.MaxInputBytes
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return errors.New("unable to read deployment directory")
		}
		if name == ".git" {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("deployment directory entry %q is not a regular file", name)
		}
		if !manifest.IsSourceFile(name) {
			return nil
		}
		if len(files) == manifest.MaxSourceFiles {
			return errors.New("too many deployment source files")
		}
		data, err := policy.ReadFile(root, name, int64(remaining))
		if err != nil {
			return fmt.Errorf("unable to read regular deployment source within the size limit: %q", name)
		}
		remaining -= len(data)
		files = append(files, manifest.SourceFile{Name: name, Data: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return manifest.RenderSource(context.Background(), files)
}

// writeRenderPreview combines validated files into one readable YAML stream.
func writeRenderPreview(output io.Writer, files [][]byte) error {
	encoder := yaml.NewEncoder(output)
	for _, data := range files {
		decoder := yaml.NewDecoder(bytes.NewReader(data))
		for {
			var doc yaml.Node
			err := decoder.Decode(&doc)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return errors.New("unable to read validated manifest for preview")
			}
			if err := encoder.Encode(&doc); err != nil {
				return errors.New("unable to write render preview")
			}
		}
	}
	return encoder.Close()
}

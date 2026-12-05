// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
)

func checkDistributionNotices(t *testing.T, binary string) {
	t.Helper()

	file, err := os.Open("kodata/third-party-notices.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	}()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := compressed.Close(); err != nil {
			t.Error(err)
		}
	}()

	var inventory struct {
		ProjectLicense string
		Toolchain      struct{ Version string }
		OCIBase        struct{ Image string }
		Modules        []struct {
			Module      string
			Checksum    string
			NoticeFiles []string
		}
	}
	var projectLicense []byte
	files := make(map[string]bool)
	archive := tar.NewReader(compressed)
	for {
		entry, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if entry.Typeflag != tar.TypeReg || files[entry.Name] {
			t.Fatalf("unexpected archive entry %q", entry.Name)
		}
		files[entry.Name] = true
		switch entry.Name {
		case "LICENSE":
			projectLicense, err = io.ReadAll(archive)
		case "manifest.json":
			err = json.NewDecoder(archive).Decode(&inventory)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	wantLicense, err := os.ReadFile("../../LICENSE")
	if err != nil {
		t.Fatal(err)
	}
	if inventory.ProjectLicense != "Apache-2.0" || !bytes.Equal(projectLicense, wantLicense) {
		t.Fatal("distribution notices must carry the project license")
	}
	config, err := os.ReadFile("../../.ko.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(config), "defaultBaseImage: "+inventory.OCIBase.Image+"\n") {
		t.Fatal("distribution notices must identify the pinned OCI base image")
	}
	build, err := buildinfo.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if inventory.Toolchain.Version != build.GoVersion {
		t.Fatalf("notices use %q, binary uses %q", inventory.Toolchain.Version, build.GoVersion)
	}
	modules := make(map[string]string, len(inventory.Modules))
	for _, module := range inventory.Modules {
		if _, exists := modules[module.Module]; exists {
			t.Fatalf("duplicate module in notices: %s", module.Module)
		}
		if len(module.NoticeFiles) == 0 {
			t.Fatalf("no notice files for %s", module.Module)
		}
		for _, name := range module.NoticeFiles {
			if !files[name] {
				t.Fatalf("missing notice file %s", name)
			}
		}
		modules[module.Module] = module.Checksum
	}
	if runtime.GOOS != "linux" {
		return
	}
	if len(modules) != len(build.Deps) {
		t.Fatalf("notices list %d modules, Linux binary links %d", len(modules), len(build.Deps))
	}
	for _, dep := range build.Deps {
		module := dep.Path + "@" + dep.Version
		if dep.Replace != nil || dep.Sum == "" || modules[module] != dep.Sum {
			t.Fatalf("distribution notices need to be updated for %s", module)
		}
	}
}

// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const (
	dopplerSourcePath = "third_party/eso-doppler/client/client.go"
	dopplerNotice     = "generated-sources/external-secrets-doppler/NOTICE"
	dopplerLicense    = "generated-sources/external-secrets-doppler/LICENSE"
)

const (
	certManagerModule  = "github.com/cert-manager/cert-manager/incus-ops-pki@v0.0.0"
	certManagerSource  = "https://proxy.golang.org/github.com/cert-manager/cert-manager/@v/v1.21.3.zip"
	certManagerRoot    = "third_party/cert-manager-pki/"
	certManagerNotice  = "generated-sources/cert-manager-pki/NOTICE"
	certManagerLicense = "generated-sources/cert-manager-pki/LICENSE"
)

type generatedSourceNotice struct {
	Path         string
	Module       string
	Source       string
	SourceSHA256 string
	SHA256       string
	NoticeFiles  []string
	SourceFiles  map[string]string
}

func checkDistributionNotices(t *testing.T, binaries []string) {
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
		GeneratedSources []generatedSourceNotice
	}
	var projectLicense, esoNotice, esoLicense []byte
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
		case dopplerNotice:
			esoNotice, err = io.ReadAll(archive)
		case dopplerLicense:
			esoLicense, err = io.ReadAll(archive)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	wantLicense, err := os.ReadFile("../../../../LICENSE")
	if err != nil {
		t.Fatal(err)
	}
	if inventory.ProjectLicense != "Apache-2.0" || !bytes.Equal(projectLicense, wantLicense) {
		t.Fatal("distribution notices must carry the project license")
	}
	config, err := os.ReadFile("../../Dockerfile.management")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), "\nFROM "+inventory.OCIBase.Image+"\n") {
		t.Fatal("distribution notices must identify the configured OCI base image or a snapshot of it")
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
	generated := make(map[string]string)
	for _, item := range inventory.GeneratedSources {
		for _, name := range item.NoticeFiles {
			if !files[name] {
				t.Fatalf("missing generated notice file %s", name)
			}
		}
		switch {
		case strings.HasPrefix(item.Module, "github.com/external-secrets/"):
			checkDopplerNotice(t, item, esoNotice, esoLicense)
			generated[item.Module] = "./third_party/eso-doppler"
		case item.Module == "sigs.k8s.io/external-dns/incus-ops-cloudflare@v0.0.0":
			if len(item.SourceFiles) != 5 {
				t.Fatal("missing ExternalDNS source hashes")
			}
			for path, want := range item.SourceFiles {
				if !strings.HasPrefix(path, "third_party/external-dns-cloudflare/") {
					t.Fatal("unexpected ExternalDNS source path")
				}
				data, err := os.ReadFile("../../" + path)
				if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != want {
					t.Fatalf("stale ExternalDNS source hash: %s", path)
				}
			}
			generated[item.Module] = "./third_party/external-dns-cloudflare"
		case item.Module == certManagerModule:
			checkCertManagerNotice(t, item)
			generated[item.Module] = "./third_party/cert-manager-pki"
		default:
			t.Fatalf("unrecognized generated module %s", item.Module)
		}
		if _, exists := modules[item.Module]; exists {
			t.Fatalf("generated module listed twice: %s", item.Module)
		}
	}
	if len(generated) != 3 {
		t.Fatal("missing generated module notices")
	}
	initModules := []string{"github.com/google/uuid", "golang.org/x/sys", "sigs.k8s.io/json"}
	linked := make(map[string]bool)
	for _, binary := range binaries {
		build, err := buildinfo.ReadFile(binary)
		if err != nil {
			t.Fatal(err)
		}
		if inventory.Toolchain.Version != build.GoVersion {
			t.Fatalf("notices use %q, binary uses %q", inventory.Toolchain.Version, build.GoVersion)
		}
		for _, dep := range build.Deps {
			module := dep.Path + "@" + dep.Version
			linked[module] = true
			if dep.Replace != nil {
				if generated[module] != dep.Replace.Path {
					t.Fatalf("distribution notices need to be updated for replaced module %s", module)
				}
			} else if runtime.GOOS == "linux" && (dep.Sum == "" || modules[module] != dep.Sum) {
				t.Fatalf("distribution notices need to be updated for %s", module)
			}
			if strings.HasSuffix(binary, "-init") && !slices.Contains(initModules, dep.Path) {
				t.Fatalf("workload init has an unexpected linked dependency: %s", module)
			}
			if strings.HasSuffix(binary, "-runtime") && strings.HasPrefix(dep.Path, "github.com/sphr2k/charmcli") {
				t.Fatalf("management runtime links the operator UI: %s", module)
			}
		}
	}
	for module := range generated {
		if !linked[module] {
			t.Fatalf("generated adapter %s is not linked by any shipped binary", module)
		}
	}
	if runtime.GOOS == "linux" && len(modules)+len(generated) != len(linked) {
		t.Fatalf("notices list %d modules, Linux binaries link %d", len(modules)+len(generated), len(linked))
	}
}

func checkDopplerNotice(t *testing.T, generated generatedSourceNotice, notice, license []byte) {
	t.Helper()
	source, err := os.ReadFile("../../" + dopplerSourcePath)
	if err != nil {
		t.Fatal(err)
	}
	upstreamLicense, err := os.ReadFile("../../third_party/eso-doppler/LICENSE")
	if err != nil {
		t.Fatal(err)
	}
	if generated.Path != dopplerSourcePath || generated.SHA256 != fmt.Sprintf("%x", sha256.Sum256(source)) ||
		!bytes.Contains(source, []byte("// Upstream: "+generated.Source+"\n")) ||
		!bytes.Contains(source, []byte("// Upstream module: "+generated.Module+"\n")) ||
		!bytes.Contains(source, []byte("// Upstream SHA-256: "+generated.SourceSHA256+"\n")) {
		t.Fatal("distribution notices must identify the exact generated Doppler source")
	}
	if !slices.Equal(generated.NoticeFiles, []string{dopplerNotice, dopplerLicense}) ||
		!bytes.HasPrefix(notice, []byte(generated.Source+"\n\nCopyright")) || !bytes.Equal(license, upstreamLicense) {
		t.Fatal("distribution notices must carry the upstream Doppler notice and license")
	}
}

// checkCertManagerNotice verifies the copied cert-manager PKI helpers: the
// recorded hash of every copied Go file matches the tree, no copied file is
// missing from the record, and the notice names the upstream source.
func checkCertManagerNotice(t *testing.T, generated generatedSourceNotice) {
	t.Helper()
	if generated.Source != certManagerSource || generated.Path != strings.TrimSuffix(certManagerRoot, "/") ||
		!slices.Equal(generated.NoticeFiles, []string{certManagerNotice, certManagerLicense}) {
		t.Fatal("distribution notices must identify the copied cert-manager source")
	}
	var copied []string
	if err := fs.WalkDir(os.DirFS("../.."), strings.TrimSuffix(certManagerRoot, "/"), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".go") {
			copied = append(copied, path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(copied) == 0 || len(copied) != len(generated.SourceFiles) {
		t.Fatalf("notices record %d copied cert-manager files, the tree has %d", len(generated.SourceFiles), len(copied))
	}
	for _, path := range copied {
		data, err := os.ReadFile("../../" + path)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != generated.SourceFiles[path] {
			t.Fatalf("stale cert-manager source hash: %s", path)
		}
	}
}

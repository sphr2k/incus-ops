// The fixture serves only synthetic credentials on a disposable Incus bridge.
package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cgi"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func main() {
	if err := serve(os.Args[1], os.Args[2], os.Args[3]); err != nil {
		log.Fatal(err)
	}
}

func serve(dir, address, scenario string) error {
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key"))
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(address, "443"))
	if err != nil {
		return err
	}
	defer listener.Close()
	token, err := os.ReadFile(filepath.Join(dir, "doppler-token"))
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/v2/", registry.New())
	git := &cgi.Handler{Path: "/usr/lib/git-core/git-http-backend", Root: "/git", Env: []string{
		"GIT_PROJECT_ROOT=" + filepath.Join(dir, "repos"), "GIT_HTTP_EXPORT_ALL=1",
	}}
	mux.Handle("/git/", git)
	mux.HandleFunc("GET /v3/configs/config/secrets/download", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Header.Get("Authorization") != "Bearer "+string(token) ||
			query.Get("project") != "fixture" || query.Get("config") != "test" {
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"DOPPLER_PROJECT":"fixture","DOPPLER_CONFIG":"test","FIXTURE_SECRET":"fixture-authorized"}`)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}}
	served := make(chan error, 1)
	go func() { served <- server.ServeTLS(listener, "", "") }()
	defer server.Close()
	digests := make(map[string]string)
	versions := []string{"before", "after", "workload", "bad-init", "nonroot"}
	if scenario == "status" {
		versions = append(versions, "prune-before", "prune-after")
	}
	if scenario == "cutover" {
		// A split management release from before the credential cutover,
		// the candidate, and the workload that needs its secret to start.
		versions = []string{"cutover-before", "after", "workload"}
	}
	for _, version := range versions {
		image, err := fixtureImage(dir, version, scenario == "status")
		if err != nil {
			return err
		}
		repository := "management"
		if version == "workload" || version == "nonroot" || strings.HasPrefix(version, "prune-") {
			repository = "app"
		}
		tag, err := name.NewTag(address + "/fixture/" + repository + ":" + version)
		if err != nil {
			return err
		}
		digest, err := image.Digest()
		if err != nil {
			return err
		}
		if scenario == "status" && version == "after" {
			index := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{
				Add:        image,
				Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}},
			})
			if err := remote.WriteIndex(tag, index); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "after-platform-digest"), []byte(digest.String()), 0644); err != nil {
				return err
			}
			digest, err = index.Digest()
			if err != nil {
				return err
			}
		} else if err := remote.Write(tag, image); err != nil {
			return err
		}
		digests[version] = digest.String()
	}
	if scenario == "status" {
		pruneDigests := digests["prune-before"] + "\n" + digests["prune-after"] + "\n"
		if err := os.WriteFile(filepath.Join(dir, "prune-digests"), []byte(pruneDigests), 0644); err != nil {
			return err
		}
	}
	digestFile := filepath.Join(dir, "digests")
	if scenario == "cutover" {
		lines := digests["cutover-before"] + "\n" + digests["after"] + "\n" + digests["workload"] + "\n"
		if err := os.WriteFile(digestFile+".tmp", []byte(lines), 0644); err != nil {
			return err
		}
		if err := os.Rename(digestFile+".tmp", digestFile); err != nil {
			return err
		}
		return <-served
	}
	if err := os.WriteFile(digestFile+".tmp", []byte(digests["before"]+"\n"+digests["after"]+"\n"+digests["workload"]+"\n"+digests["bad-init"]+"\n"+digests["nonroot"]+"\n"), 0644); err != nil {
		return err
	}
	if err := os.Rename(digestFile+".tmp", digestFile); err != nil {
		return err
	}
	return <-served
}

func fixtureImage(dir, version string, labelRelease bool) (v1.Image, error) {
	entrypoint := "/ko-app/incus-ops"
	binaryName := "incus-ops-before"
	// A split release carries a dedicated init next to its runtime.
	initName := ""
	switch version {
	case "after", "bad-init":
		entrypoint = "/ko-app/incus-ops-runtime"
		binaryName, initName = "incus-ops-runtime", "incus-ops-init"
	case "cutover-before":
		entrypoint = "/ko-app/incus-ops-runtime"
		binaryName, initName = "incus-ops-runtime-pre-cutover", "incus-ops-init-pre-cutover"
	case "workload", "nonroot", "prune-before", "prune-after":
		entrypoint = "/fixture-workload"
		binaryName = "fixture-workload"
	}
	binary, err := os.ReadFile(filepath.Join(dir, binaryName))
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	var layer bytes.Buffer
	archive := tar.NewWriter(&layer)
	for _, directory := range []string{"ko-app", "etc", "etc/ssl", "etc/ssl/certs"} {
		if err := archive.WriteHeader(&tar.Header{Name: directory + "/", Typeflag: tar.TypeDir, Mode: 0755}); err != nil {
			return nil, err
		}
	}
	if version == "workload" || version == "nonroot" || strings.HasPrefix(version, "prune-") {
		if err := archive.WriteHeader(&tar.Header{Name: "fixture-ready/", Typeflag: tar.TypeDir, Mode: 0777}); err != nil {
			return nil, err
		}
	}
	type fixtureFile struct {
		name string
		mode int64
		data []byte
	}
	uid, gid := "65532", "65532"
	if version == "nonroot" {
		// Image identity differs from the broker (65532). The reconciler may
		// declare oci.gid to join the broker group without widening sockets.
		uid, gid = "4242", "4242"
	}
	files := []fixtureFile{
		{entrypoint[1:], 0755, binary},
		{"etc/ssl/certs/ca-certificates.crt", 0644, ca},
		{"etc/passwd", 0644, []byte("fixture:x:" + uid + ":" + gid + ":fixture:/:/bin/false\n")},
		{"etc/group", 0644, []byte("fixture:x:" + gid + ":\n")},
		{"fixture-version", 0644, []byte(version + "\n")},
	}
	if initName != "" {
		init, err := os.ReadFile(filepath.Join(dir, initName))
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(init)
		if version == "bad-init" {
			digest = sha256.Sum256([]byte("mismatched dedicated init fixture"))
		}
		launcher, err := os.ReadFile(filepath.Join(dir, "fixture-workload"))
		if err != nil {
			return nil, err
		}
		if version == "bad-init" {
			files = append(files, fixtureFile{"fixture-record-init-rejection", 0444, nil})
		}
		files = append(files, fixtureFile{"ko-app/incus-ops", 0755, launcher},
			fixtureFile{"ko-app/incus-ops-init", 0755, init},
			fixtureFile{"ko-app/incus-ops-init.sha256", 0644, []byte(fmt.Sprintf("%x\n", digest))})
	}
	for _, file := range files {
		if err := archive.WriteHeader(&tar.Header{Name: file.name, Mode: file.mode, Size: int64(len(file.data))}); err != nil {
			return nil, err
		}
		if _, err := archive.Write(file.data); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	imageLayer, err := tarball.LayerFromReader(&layer)
	if err != nil {
		return nil, err
	}
	image, err := mutate.AppendLayers(empty.Image, imageLayer)
	if err != nil {
		return nil, err
	}
	config, err := image.ConfigFile()
	if err != nil {
		return nil, err
	}
	config.OS = "linux"
	config.Architecture = "amd64"
	config.Config = v1.Config{Entrypoint: []string{entrypoint}, User: uid + ":" + gid, WorkingDir: "/"}
	if strings.HasPrefix(version, "prune-") {
		config.Config.Env = []string{"FIXTURE_SECRET=fixture-authorized"}
	}
	if labelRelease && (version == "before" || version == "after") {
		versionLabel, revisionLabel := "v0.1.0", strings.Repeat("a", 40)
		if version == "after" {
			versionLabel, revisionLabel = "v0.1.1", strings.Repeat("b", 40)
		}
		config.Config.Labels = map[string]string{
			"org.opencontainers.image.version":  versionLabel,
			"org.opencontainers.image.revision": revisionLabel,
		}
	}
	return mutate.ConfigFile(image, config)
}

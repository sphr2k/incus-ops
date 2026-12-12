package gitsource

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestPollRenderedPlatformSnapshot(t *testing.T) {
	fixture := newGitFixture(t)
	example := filepath.Join("..", "..", "examples", "platform-config")
	var files []manifest.SourceFile
	var platform string
	for _, name := range []string{"platform.yaml", "caddy.yaml.gotmpl", "storage.yaml.gotmpl", "includes/Caddyfile.gotmpl"} {
		data, err := os.ReadFile(filepath.Join(example, name))
		if err != nil {
			t.Fatal(err)
		}
		fixture.commit("manifests/"+name, string(data))
		files = append(files, manifest.SourceFile{Name: name, Data: data})
		if name == "platform.yaml" {
			platform = string(data)
		}
	}
	files = append(files, manifest.SourceFile{Name: "data.yaml", Data: []byte(volume)})

	source := fixture.source()
	first, err := source.Poll(t.Context())
	if err != nil || !first.Fresh || !first.Changed {
		t.Fatalf("initial poll: %+v, %v", first, err)
	}
	firstSet, err := first.Snapshot.Manifests()
	if err != nil {
		t.Fatal(err)
	}
	local, err := manifest.RenderSource(t.Context(), files)
	if err != nil {
		t.Fatal(err)
	}
	localSet, err := manifest.DecodeFiles(fixture.config.Project, local)
	if err != nil || !reflect.DeepEqual(localSet, firstSet) {
		t.Fatalf("local and Git desired states differ: %v", err)
	}
	if len(firstSet.StorageVolumes) != 2 || !slices.ContainsFunc(firstSet.StorageVolumes, func(v manifest.StorageVolume) bool { return v.Metadata.Name == "data" }) {
		t.Fatal("plain manifest was lost")
	}

	const newDomain = "next.example.test"
	nextRevision := fixture.commit("manifests/platform.yaml", strings.Replace(platform, "homelab.example.test", newDomain, 1))
	next, err := source.Poll(t.Context())
	if err != nil || !next.Fresh || !next.Changed || next.Snapshot.Revision != nextRevision {
		t.Fatalf("platform-only poll: %+v, %v", next, err)
	}
	for _, test := range []struct {
		snapshot Snapshot
		domain   string
	}{{first.Snapshot, "homelab.example.test"}, {next.Snapshot, newDomain}} {
		set, err := test.snapshot.Manifests()
		if err != nil {
			t.Fatal(err)
		}
		caddy := set.Instances[0].Spec
		if caddy.Incus.Description == nil || *caddy.Incus.Description != "Caddy ingress for *."+test.domain ||
			len(caddy.ConfigurationRefs) != 1 || caddy.ConfigurationRefs[0].Name != set.Configurations[0].Metadata.Name ||
			!strings.Contains(*set.Configurations[0].Spec.Files["/etc/caddy/Caddyfile"].Value, "https://*."+test.domain+" {") ||
			!strings.Contains(*set.Configurations[0].Spec.Files["/etc/caddy/Caddyfile"].Value, "{env.CLOUDFLARE_DNS_TOKEN}") {
			t.Fatalf("snapshot did not resolve both manifest and file content for %s", test.domain)
		}
	}

	badRevision := fixture.commit("manifests/platform.yaml", "storage: {defaultPool: local}\n")
	rejected, err := source.Poll(t.Context())
	if err == nil || !strings.Contains(err.Error(), "evaluation failed") || rejected.Fresh || rejected.Changed ||
		rejected.FetchedRevision != badRevision || rejected.Snapshot.Revision != nextRevision {
		t.Fatalf("invalid render was not rejected: %+v, %v", rejected, err)
	}
}

package gitsource

import (
	"os"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestPollKeepsIngressFilesWhenCandidateIsRejected(t *testing.T) {
	fixture := newGitFixture(t)
	data, err := os.ReadFile("../../.ci/ingress/source.yaml")
	if err != nil {
		t.Fatal(err)
	}
	good := strings.ReplaceAll(string(data), "project: fixture", "project: "+fixture.config.Project)
	revision := fixture.commit("manifests/gateway.yaml", good)
	source := fixture.source()
	accepted, err := source.Poll(t.Context())
	if err != nil || !accepted.Fresh || accepted.Snapshot.Revision != revision {
		t.Fatalf("Ingress revision was not accepted: %+v, %v", accepted, err)
	}

	// Adding a second proxy route to the shared policy must require its
	// own backend grant before the policy can forward the access token.
	bad := strings.Replace(good, "      console-ui:", `
      ungranted-origin:
        auth: console-oidc
        backendRef: {name: http-origin}
      console-ui:`, 1)
	fixture.commit("manifests/gateway.yaml", bad)
	rejected, err := source.Poll(t.Context())
	if err == nil || !strings.Contains(err.Error(), "must cover every destination") ||
		rejected.Fresh || rejected.Snapshot.Revision != revision {
		t.Fatalf("invalid Ingress displaced the accepted revision: %+v, %v", rejected, err)
	}
	set, err := rejected.Snapshot.Manifests()
	if err != nil {
		t.Fatal(err)
	}
	configs, err := set.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	gateway := configs[manifest.Identity{Kind: manifest.InstanceKind, Project: fixture.config.Project, Name: "gateway"}]
	if len(gateway.SecretFiles) != 1 || gateway.Binding == nil {
		t.Fatal("accepted gateway tree was lost after rejection")
	}
	file := "/fixture/resources/native/gateway.envoyproxy.io__SecurityPolicy__default__console-oidc.yaml"
	if !strings.Contains(gateway.SecretFiles[0].StaticFiles[file], "forwardAccessToken") {
		t.Fatal("accepted route policy was lost after rejection")
	}
}

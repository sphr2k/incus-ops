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

	// A second route on the shared policy whose destinations cannot be proven
	// (here a mirror) must not be admitted while the policy forwards the token.
	bad := strings.Replace(good, "      console-ui:", `
      ungranted-origin:
        auth: console-oidc
        rules:
          - matches: [{path: {type: PathPrefix, value: /mirror}}]
            filters:
              - type: RequestMirror
                requestMirror: {backendRef: {name: http-origin}}
            backendRefs:
              - {group: gateway.envoyproxy.io, kind: Backend, name: http-origin}
      console-ui:`, 1)
	fixture.commit("manifests/gateway.yaml", bad)
	rejected, err := source.Poll(t.Context())
	if err == nil || !strings.Contains(err.Error(), "cannot prove destinations") ||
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

func TestPollBindsIngressGatewayFromGit(t *testing.T) {
	fixture := newGitFixture(t)
	data, err := os.ReadFile("../../.ci/ingress/source.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var authored []string
	for _, doc := range strings.Split(string(data), "\n---\n") {
		if strings.Contains(doc, "\nkind: Gateway\n") {
			fixture.commit("assets/gateway.yaml", doc)
			continue
		}
		doc = strings.Replace(doc, "        jwt-policy.yaml:", "        gateway.yaml:\n          valueFrom: {gitPath: assets/gateway.yaml}\n        jwt-policy.yaml:", 1)
		authored = append(authored, strings.ReplaceAll(doc, "project: fixture", "project: "+fixture.config.Project))
	}
	revision := fixture.commit("manifests/gateway.yaml", strings.Join(authored, "\n---\n"))
	source := fixture.source()
	accepted, err := source.Poll(t.Context())
	if err != nil || !accepted.Fresh || accepted.Snapshot.Revision != revision {
		t.Fatalf("Ingress with a Git-backed Gateway was not accepted: %v", err)
	}
	if _, err := accepted.Snapshot.Manifests(); err != nil {
		t.Fatalf("accepted Git-backed Gateway could not be decoded: %v", err)
	}
	fixture.commit("assets/gateway.yaml", "apiVersion: gateway.networking.k8s.io/v1\nkind: Gateway\nmetadata: {name: edge, namespace: default}\nspec: {listeners: []}\n")
	rejected, err := source.Poll(t.Context())
	if err == nil || !strings.Contains(err.Error(), "compatible protocol") ||
		rejected.Fresh || rejected.Snapshot.Revision != revision {
		t.Fatalf("Gateway asset without its listener displaced the accepted revision: %v", err)
	}
}

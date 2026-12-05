package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sphr2k/incus-ops/internal/gitsource"
)

func TestGitFixtureUsesVerifiedHTTPSAndValidManifests(t *testing.T) {
	fixture, err := startGitFixture("127.0.0.1", "fixture-pool", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fixture.close)

	dir := t.TempDir()
	caPath := filepath.Join(dir, "git-ca.crt")
	tokenPath := filepath.Join(dir, "git-token")
	if err := os.WriteFile(caPath, fixture.ca, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenPath, []byte(fixture.token), 0600); err != nil {
		t.Fatal(err)
	}
	config := gitsource.Config{URL: fixture.url, Ref: sourceRef, Path: ".", Project: "fixture-project", CAFile: caPath, TokenFile: tokenPath}
	source, err := gitsource.New(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	result, err := source.Poll(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !result.Fresh || !result.Changed || result.Snapshot.Revision != fixture.revision {
		t.Fatal("expected the advertised fixture revision to be accepted")
	}

	config.TokenFile = ""
	anonymous, err := gitsource.New(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := anonymous.Poll(t.Context()); err == nil || result.Fresh {
		t.Fatal("the fixture accepted an anonymous Git fetch")
	}
}

package management

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// crossReleaseFixtures is staged by the previous release in CI.
const crossReleaseFixtures = "testdata/cross-release"

// removedForm is the admission error for a revision in the credential form
// that ADR-040 removed.
const removedForm = "ADR-040"

func fixtureInputs(t *testing.T, dir string) []io.Reader {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("%s: no manifests", dir)
	}
	var inputs []io.Reader
	for _, file := range files {
		f, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		inputs = append(inputs, f)
	}
	return inputs
}

// decodeFixture decodes a fixture as Git admission does. removed reports a
// fixture in the credential form that ADR-040 removed; only a release before
// it can stage that fixture.
func decodeFixture(t *testing.T, dir string) (set manifest.Set, removed bool) {
	t.Helper()
	set, err := manifest.Decode("", fixtureInputs(t, dir)...)
	if err != nil {
		if !strings.Contains(err.Error(), removedForm) {
			t.Fatalf("%s: %v", dir, err)
		}
		return manifest.Set{}, true
	}
	return set, false
}

func decodeFixtureDir(t *testing.T, dir string) manifest.Set {
	t.Helper()
	set, removed := decodeFixture(t, dir)
	if removed {
		t.Fatalf("%s uses the removed credential form", dir)
	}
	return set
}

// executable fills the plan fields that the staged identity does not cover.
func executable(p Plan) Plan {
	p.Owner, p.Phase = uuid.New(), staged
	p.Bootstrap, p.PreviousCommit, p.Commit = strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	p.From, p.FromImage, p.ToImage = strings.Repeat("d", 64), strings.Repeat("e", 64), strings.Repeat("f", 64)
	p.ReconcilerSpec, p.BrokerSpec = strings.Repeat("1", 64), strings.Repeat("2", 64)
	p.Architecture, p.Reconciler, p.Broker = "x86_64", "reconcile", "broker"
	return p
}

// TestCrossReleaseExecute executes handoffs that the previous release staged
// (#453). It runs from .ci/cross-release/run.sh with the staged plans.
//
// A fixture in the credential form that ADR-040 removed is staged by a
// release before ADR-040. This build executes it from the staged snapshot,
// rejects the unchanged Git revision instead of staging again, and accepts
// the fixture's migrated counterpart (<name>-managed) as a handoff on the
// same image. A fixture that only this build decodes is not staged.
func TestCrossReleaseExecute(t *testing.T) {
	in := os.Getenv("CROSS_RELEASE_IN")
	if in == "" {
		t.Skip("cross-release execution runs from .ci/cross-release/run.sh")
	}
	data, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Staged      map[string]Plan   `json:"staged"`
		Undecodable map[string]string `json:"undecodable"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	dirs, err := os.ReadDir(crossReleaseFixtures)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		t.Run(dir.Name(), func(t *testing.T) {
			set, removed := decodeFixture(t, filepath.Join(crossReleaseFixtures, dir.Name()))
			p, ok := result.Staged[dir.Name()]
			if !ok {
				// Only a grammar that the previous release does not know may
				// stay unstaged; a removed-form fixture is staged before ADR-040.
				if _, undecodable := result.Undecodable[dir.Name()]; !undecodable || removed {
					t.Fatalf("the previous release did not stage this fixture: %s", result.Undecodable[dir.Name()])
				}
				return
			}
			// The successor's helper reproduces the staged target identity.
			if p = executable(p); !p.valid() {
				t.Fatalf("this release rejects the staged plan (identity scheme %d)", p.IdentityScheme)
			}
			desired, err := p.Desired()
			if err != nil {
				t.Fatal(err)
			}
			if removed {
				// The successor keeps the staged revision active and waits for
				// a migrated revision, which is a handoff on the same image.
				managed := filepath.Join(crossReleaseFixtures, dir.Name()+"-managed")
				if _, err := os.Stat(managed); err != nil {
					return
				}
				transition, err := decodeFixtureDir(t, managed).ManagementTransition(desired)
				if err != nil || !transition.CredentialsMigrated || transition.ImageChanged {
					t.Fatalf("the migrated revision is no credential migration: %+v, %v", transition, err)
				}
				return
			}
			// After the handoff, the successor reads the same Git revision.
			// It must not see a management change and stage itself again.
			if _, same := set.MatchManagementIdentity(p.To); !same {
				t.Fatal("the successor sees a management identity change in the unchanged revision")
			}
		})
	}
	for name := range result.Staged {
		if !slices.ContainsFunc(dirs, func(d os.DirEntry) bool { return d.Name() == name }) {
			t.Fatalf("staged fixture %s has no counterpart", name)
		}
	}
}

// TestCrossReleaseFixturesStageInThisRelease keeps the fixtures valid for
// the release that will stage them next.
func TestCrossReleaseFixturesStageInThisRelease(t *testing.T) {
	dirs, err := os.ReadDir(crossReleaseFixtures)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		set, removed := decodeFixture(t, filepath.Join(crossReleaseFixtures, dir.Name()))
		if removed {
			// Only releases before ADR-040 stage this fixture.
			continue
		}
		p, err := StagePlan(set)
		if err != nil || p.IdentityScheme != manifest.ManagementIdentityScheme {
			t.Fatalf("%s: %v (scheme %d)", dir.Name(), err, p.IdentityScheme)
		}
		if _, err := executable(p).Desired(); err != nil {
			t.Fatalf("%s: %v", dir.Name(), err)
		}
	}
}

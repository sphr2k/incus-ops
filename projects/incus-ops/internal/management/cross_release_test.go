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

func decodeFixtureDir(t *testing.T, dir string) manifest.Set {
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
	set, err := manifest.Decode("", inputs...)
	if err != nil {
		t.Fatalf("%s: %v", dir, err)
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
func TestCrossReleaseExecute(t *testing.T) {
	in := os.Getenv("CROSS_RELEASE_IN")
	if in == "" {
		t.Skip("cross-release execution runs from .ci/cross-release/run.sh")
	}
	data, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	var staged map[string]Plan
	if err := json.Unmarshal(data, &staged); err != nil {
		t.Fatal(err)
	}
	dirs, err := os.ReadDir(crossReleaseFixtures)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		t.Run(dir.Name(), func(t *testing.T) {
			p, ok := staged[dir.Name()]
			if !ok {
				t.Fatal("the previous release did not stage this fixture")
			}
			// The successor's helper reproduces the staged target identity.
			if p = executable(p); !p.valid() {
				t.Fatalf("this release rejects the staged plan (identity scheme %d)", p.IdentityScheme)
			}
			if _, err := p.Desired(); err != nil {
				t.Fatal(err)
			}
			// After the handoff, the successor reads the same Git revision.
			// It must not see a management change and stage itself again.
			set := decodeFixtureDir(t, filepath.Join(crossReleaseFixtures, dir.Name()))
			if _, same := set.MatchManagementIdentity(p.To); !same {
				t.Fatal("the successor sees a management identity change in the unchanged revision")
			}
			// The handoff ends with the reconciler in the fixed credentials layout.
			assertLegacyMigrates(t, set)
		})
	}
	for name := range staged {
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
		p, err := StagePlan(decodeFixtureDir(t, filepath.Join(crossReleaseFixtures, dir.Name())))
		if err != nil || p.IdentityScheme != manifest.ManagementIdentityScheme {
			t.Fatalf("%s: %v (scheme %d)", dir.Name(), err, p.IdentityScheme)
		}
		if _, err := executable(p).Desired(); err != nil {
			t.Fatalf("%s: %v", dir.Name(), err)
		}
	}
}

// TestFixedLayoutFixturesStage keeps the revisions without the legacy
// declarations valid for this release. The previous release cannot stage them
// before it accepts the fixed layout, so they are checked here only.
func TestFixedLayoutFixturesStage(t *testing.T) {
	const fixtures = "testdata/fixed-layout"
	dirs, err := os.ReadDir(fixtures)
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no fixed-layout fixtures: %v", err)
	}
	for _, dir := range dirs {
		set := decodeFixtureDir(t, filepath.Join(fixtures, dir.Name()))
		if set.IncusOps.Spec.Credentials != nil {
			t.Fatalf("%s declares the legacy credentials", dir.Name())
		}
		p, err := StagePlan(set)
		if err != nil || p.IdentityScheme != manifest.ManagementIdentityScheme {
			t.Fatalf("%s: %v (scheme %d)", dir.Name(), err, p.IdentityScheme)
		}
		if _, err := executable(p).Desired(); err != nil {
			t.Fatalf("%s: %v", dir.Name(), err)
		}
		if volumes := set.LegacyCredentialVolumes(); len(volumes) != 0 {
			t.Fatalf("%s names legacy volumes: %v", dir.Name(), volumes)
		}
	}
}

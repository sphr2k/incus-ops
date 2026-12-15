package gitsource

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const volume = `---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "StorageVolume",
  metadata: {
    name: "data",
  },
  spec: {
    pool: "local",
  },
}
`

// A real Git repository served over HTTPS makes polling, ref resolution and
// authentication observable without credentials or network dependencies.
type gitFixture struct {
	t          *testing.T
	repo       string
	config     Config
	token      string
	stall      atomic.Bool
	redirect   atomic.Bool
	redirected atomic.Int32
}

func newGitFixture(t *testing.T) *gitFixture {
	t.Helper()
	fixture := &gitFixture{t: t, repo: t.TempDir(), token: "SYNTHETIC_GIT_TOKEN"}
	fixture.git("init", "--initial-branch=main", "--object-format=sha1")
	fixture.git("config", "uploadpack.allowReachableSHA1InWant", "true")
	fixture.commit("manifests/data.yaml", volume)

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env: []string{
			"GIT_PROJECT_ROOT=" + fixture.repo,
			"GIT_HTTP_EXPORT_ALL=1",
			"GIT_CONFIG_GLOBAL=" + os.DevNull,
			"GIT_CONFIG_NOSYSTEM=1",
			"PATH=" + os.Getenv("PATH"),
		},
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fixture.stall.Load() {
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/unexpected" {
			fixture.redirected.Add(1)
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		user, password, ok := r.BasicAuth()
		if !ok || user != "x-access-token" || password != fixture.token {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		if fixture.redirect.Load() {
			http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	ca := filepath.Join(t.TempDir(), "git-ca.pem")
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(ca, certificate, 0600); err != nil {
		t.Fatal(err)
	}
	fixture.config = Config{
		URL:       server.URL + "/.git",
		Ref:       "refs/heads/main",
		Path:      "manifests",
		Project:   "example",
		CAFile:    ca,
		TokenFile: filepath.Join(t.TempDir(), "token"),
		Timeout:   10 * time.Second,
	}
	fixture.writeToken(fixture.token)
	return fixture
}

func (fixture *gitFixture) git(args ...string) string {
	fixture.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = fixture.repo
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_COUNT=0",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		fixture.t.Fatalf("git %v: %v: %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func (fixture *gitFixture) commit(path, content string) string {
	fixture.t.Helper()
	name := filepath.Join(fixture.repo, path)
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		fixture.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0600); err != nil {
		fixture.t.Fatal(err)
	}
	fixture.git("add", "--", path)
	fixture.git("commit", "-m", "update "+path)
	return fixture.git("rev-parse", "HEAD")
}

func (fixture *gitFixture) writeToken(token string) {
	fixture.t.Helper()
	if err := os.WriteFile(fixture.config.TokenFile, []byte(token+"\n"), 0600); err != nil {
		fixture.t.Fatal(err)
	}
}

func (fixture *gitFixture) source() *Source {
	fixture.t.Helper()
	source, err := New(fixture.t.Context(), fixture.config)
	if err != nil {
		fixture.t.Fatal(err)
	}
	fixture.t.Cleanup(func() {
		if err := source.Close(); err != nil {
			fixture.t.Error(err)
		}
	})
	return source
}

func TestPollVerifiedSnapshots(t *testing.T) {
	fixture := newGitFixture(t)
	source := fixture.source()
	firstRevision := fixture.git("rev-parse", "HEAD")
	first, err := source.Poll(t.Context())
	if err != nil || !first.Fresh || !first.Changed || first.FetchedRevision != firstRevision ||
		first.Snapshot.Revision != firstRevision || first.VerifiedAt.IsZero() {
		t.Fatalf("first poll: %+v, %v", first, err)
	}
	got, err := first.Snapshot.Manifests()
	if err != nil || len(got.StorageVolumes) != 1 || got.StorageVolumes[0].Metadata.Name != "data" {
		t.Fatalf("first manifests: %+v, %v", got, err)
	}
	got.StorageVolumes[0].Metadata.Name = "changed by caller"

	same, err := source.Poll(t.Context())
	if err != nil || !same.Fresh || same.Changed || same.VerifiedAt.Before(first.VerifiedAt) {
		t.Fatalf("unchanged poll: %+v, %v", same, err)
	}
	unchanged, err := same.Snapshot.Manifests()
	if err != nil || unchanged.StorageVolumes[0].Metadata.Name != "data" {
		t.Fatalf("snapshot mutation: %+v, %v", unchanged, err)
	}

	fixture.writeToken("SYNTHETIC_WRONG_TOKEN")
	stale, err := source.Poll(t.Context())
	if err == nil || strings.Contains(err.Error(), "SYNTHETIC") || stale.Fresh || stale.Changed ||
		stale.FetchedRevision != "" || stale.Snapshot.Revision != firstRevision ||
		stale.VerifiedAt != same.VerifiedAt || stale.CheckedAt.Before(same.CheckedAt) {
		t.Fatalf("auth failure: %+v, %v", stale, err)
	}

	const blockYAML = `apiVersion: incus-ops.io/v1alpha1
kind: StorageVolume
metadata: {name: other}
spec:
  pool: local
`
	invalid := blockYAML + "  pool: another\n"
	badRevision := fixture.commit("manifests/broken.yaml", invalid)
	fixture.writeToken(fixture.token)
	rejected, err := source.Poll(t.Context())
	if err == nil || !strings.Contains(err.Error(), "duplicate mapping key") || rejected.Fresh || rejected.FetchedRevision != badRevision ||
		rejected.Snapshot.Revision != firstRevision {
		t.Fatalf("invalid block YAML revision: %+v, %v", rejected, err)
	}

	next := fixture.commit("manifests/broken.yaml", blockYAML)
	recovered, err := source.Poll(t.Context())
	if err != nil || !recovered.Fresh || !recovered.Changed || recovered.Snapshot.Revision != next {
		t.Fatalf("recovered poll: %+v, %v", recovered, err)
	}

	recoveredSet, err := recovered.Snapshot.Manifests()
	if err != nil || len(recoveredSet.StorageVolumes) != 2 || recoveredSet.StorageVolumes[0].Metadata.Name != "other" {
		t.Fatalf("recovered YAML manifest set: %+v, %v", recoveredSet, err)
	}

	fixture.git("reset", "--hard", firstRevision)
	regressed, err := source.Poll(t.Context())
	if err == nil || !strings.Contains(err.Error(), "does not descend") || regressed.Fresh ||
		regressed.Snapshot.Revision != next || regressed.FetchedRevision != firstRevision {
		t.Fatalf("regressing poll: %+v, %v", regressed, err)
	}
}

func TestPollIncludesKYAMLFiles(t *testing.T) {
	fixture := newGitFixture(t)
	source := fixture.source()
	const filename = "manifests/apps/fixture.kyaml"
	const instance = `---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "Instance",
  metadata: {name: "app"},
  spec: {incus: {type: "container"}, allowRestart: false},
}
`
	acceptedRevision := fixture.commit(filename, instance)
	accepted, err := source.Poll(t.Context())
	if err != nil || !accepted.Fresh || accepted.Snapshot.Revision != acceptedRevision {
		t.Fatalf("valid KYAML snapshot: %+v, %v", accepted, err)
	}
	set, err := accepted.Snapshot.Manifests()
	if err != nil || len(set.StorageVolumes) != 1 || len(set.Instances) != 1 {
		t.Fatalf("Git did not include both manifest files: %+v, %v", set, err)
	}
	allowRestart := set.Instances[0].Spec.AllowRestart
	if allowRestart == nil || *allowRestart {
		t.Fatalf("expected the explicit false restart policy, got %+v", set.Instances[0].Spec)
	}

	rejectedRevision := fixture.commit(filename, strings.Replace(instance, "allowRestart: false", "allowRestart: False", 1))
	rejected, err := source.Poll(t.Context())
	if err == nil || !strings.Contains(err.Error(), "KYAML requires lowercase booleans") ||
		rejected.Fresh || rejected.FetchedRevision != rejectedRevision || rejected.Snapshot.Revision != acceptedRevision {
		t.Fatalf("invalid KYAML snapshot: %+v, %v", rejected, err)
	}
}

func TestPollCancellationAndRetry(t *testing.T) {
	fixture := newGitFixture(t)
	source := fixture.source()
	fixture.stall.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	stale, err := source.Poll(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || stale.Fresh || time.Since(start) > 3*time.Second {
		t.Fatalf("cancelled poll: %+v, %v", stale, err)
	}

	fixture.stall.Store(false)
	retry, err := source.Poll(t.Context())
	if err != nil || !retry.Fresh || !retry.Changed {
		t.Fatalf("retry after cancellation: %+v, %v", retry, err)
	}
}

func TestPollUsesVerifiedHTTPSWithoutGitOnPath(t *testing.T) {
	fixture := newGitFixture(t)
	fixture.config.URL += "/"
	t.Setenv("PATH", t.TempDir())
	source := fixture.source()
	accepted, err := source.Poll(t.Context())
	if err != nil || !accepted.Fresh {
		t.Fatalf("fetch without Git on PATH: %v", err)
	}

	fixture.redirect.Store(true)
	got, err := source.Poll(t.Context())
	if err == nil || got.Fresh || got.Snapshot.Revision != accepted.Snapshot.Revision || fixture.redirected.Load() != 0 {
		t.Fatal("Git source followed an HTTPS redirect or discarded its prior snapshot")
	}

	fixture.redirect.Store(false)
	fixture.config.CAFile = ""
	if got, err := fixture.source().Poll(t.Context()); err == nil || got.Fresh {
		t.Fatal("Git source accepted a server signed by an untrusted CA")
	}
}

func TestPollRejectsUnsafeTreeAndEmptySnapshot(t *testing.T) {
	fixture := newGitFixture(t)
	source := fixture.source()
	accepted, err := source.Poll(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		wantError string
		mutate    func()
	}{
		{"symlink", "regular files", func() {
			if err := os.Symlink("../outside.yaml", filepath.Join(fixture.repo, "manifests/link.yaml")); err != nil {
				t.Fatal(err)
			}
			fixture.git("add", "manifests/link.yaml")
		}},
		{"gitlink", "regular files", func() {
			fixture.git("update-index", "--add", "--cacheinfo", "160000", accepted.Snapshot.Revision, "manifests/vendor")
		}},
		{"oversize", "size limit", func() {
			name := filepath.Join(fixture.repo, "manifests/large.yaml")
			if err := os.WriteFile(name, []byte(strings.Repeat("x", 1<<20+1)), 0600); err != nil {
				t.Fatal(err)
			}
			fixture.git("add", "manifests/large.yaml")
		}},
		{"empty snapshot", "no manifests provided", func() {
			fixture.git("mv", "manifests/data.yaml", "manifests/README.txt")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture.git("reset", "--hard", accepted.Snapshot.Revision)
			test.mutate()
			fixture.git("commit", "-m", test.name)
			got, err := source.Poll(t.Context())
			if err == nil || !strings.Contains(err.Error(), test.wantError) || got.Fresh ||
				got.Snapshot.Revision != accepted.Snapshot.Revision {
				t.Fatalf("unsafe revision: %+v, %v", got, err)
			}
		})
	}
}

func TestPollPinnedRevisions(t *testing.T) {
	fixture := newGitFixture(t)
	first := fixture.git("rev-parse", "HEAD")
	fixture.git("tag", "-a", "initial", "-m", "pinned", first)
	fixture.commit("manifests/data.yaml", strings.Replace(volume, `name: "data"`, `name: "other"`, 1))
	for _, ref := range []string{"refs/tags/initial", first} {
		fixture.config.Ref = ref
		result, err := fixture.source().Poll(t.Context())
		if err != nil || !result.Fresh || result.Snapshot.Revision != first {
			t.Fatalf("pinned revision: %+v, %v", result, err)
		}
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, test := range []Config{
		{URL: "file:///repo", Ref: "refs/heads/main", Path: "."},
		{URL: "https://user:secret@example.test/repo", Ref: "refs/heads/main", Path: "."},
		{URL: "https://example.test/repo", Ref: "refs/heads/main:other", Path: "."},
		{URL: "https://example.test/repo", Ref: "refs/heads/main", Path: "../manifests"},
		{URL: "https://example.test/repo", Ref: "refs/heads/main", Path: ".", AcceptedRevision: "--not-a-commit"},
	} {
		if source, err := New(t.Context(), test); err == nil {
			_ = source.Close()
			t.Fatal("invalid configuration accepted")
		} else if strings.Contains(err.Error(), "user:secret") {
			t.Fatal("Git credentials leaked in validation error")
		}
	}
}

func TestPollAllowsConfiguredHistoryRewrite(t *testing.T) {
	fixture := newGitFixture(t)
	first := fixture.git("rev-parse", "HEAD")
	fixture.commit("manifests/data.yaml", strings.Replace(volume, `name: "data"`, `name: "other"`, 1))
	fixture.config.AllowNonFastForward = true
	source := fixture.source()
	if result, err := source.Poll(t.Context()); err != nil || !result.Changed {
		t.Fatalf("initial poll: %+v, %v", result, err)
	}

	fixture.git("reset", "--hard", first)
	if result, err := source.Poll(t.Context()); err != nil || !result.Changed || result.Snapshot.Revision != first {
		t.Fatalf("opt-in history rewrite: %+v, %v", result, err)
	}
}

func TestPollAnchorsHistoryAfterRestart(t *testing.T) {
	fixture := newGitFixture(t)
	first := fixture.git("rev-parse", "HEAD")
	accepted := fixture.commit("manifests/data.yaml", strings.Replace(volume, `name: "data"`, `name: "accepted"`, 1))
	fixture.config.AcceptedRevision = accepted

	t.Run("unchanged commit reconstructs snapshot", func(t *testing.T) {
		result, err := fixture.source().Poll(t.Context())
		if err != nil || !result.Fresh || result.Snapshot.Revision != accepted {
			t.Fatalf("reconstructing accepted snapshot: %+v, %v", result, err)
		}
		set, err := result.Snapshot.Manifests()
		if err != nil || len(set.StorageVolumes) != 1 {
			t.Fatalf("accepted snapshot has no manifest: %+v, %v", set, err)
		}
	})
	t.Run("advanced commit must descend from anchor", func(t *testing.T) {
		next := fixture.commit("manifests/data.yaml", strings.Replace(volume, `name: "data"`, `name: "newer"`, 1))
		result, err := fixture.source().Poll(t.Context())
		if err != nil || !result.Fresh || result.Snapshot.Revision != next {
			t.Fatalf("verifying descendant: %+v, %v", result, err)
		}
	})
	t.Run("rewind cannot activate an unverified snapshot", func(t *testing.T) {
		fixture.git("reset", "--hard", first)
		result, err := fixture.source().Poll(t.Context())
		if err == nil || result.Fresh || result.Snapshot.Revision != "" || result.FetchedRevision != first {
			t.Fatalf("rewind accepted after restart: %+v, %v", result, err)
		}
	})
	t.Run("diverged history cannot activate an unverified snapshot", func(t *testing.T) {
		next := fixture.commit("manifests/data.yaml", strings.Replace(volume, `name: "data"`, `name: "diverged"`, 1))
		result, err := fixture.source().Poll(t.Context())
		if err == nil || result.Fresh || result.Snapshot.Revision != "" || result.FetchedRevision != next {
			t.Fatalf("diverged branch accepted after restart: %+v, %v", result, err)
		}
	})
}

func TestPollUsesAcceptedHistoryAfterRejectedCandidate(t *testing.T) {
	ctx := t.Context()
	fixture := newGitFixture(t)
	source := fixture.source()
	active := fixture.git("rev-parse", "HEAD")
	first, err := source.PollFromAccepted(ctx, "")
	if err != nil || !first.Fresh || first.Snapshot.Revision != active {
		t.Fatalf("initial poll: %+v, %v", first, err)
	}

	// This is valid KYAML but its storage pool is outside the runtime's scope.
	rejected := fixture.commit("manifests/data.yaml", strings.Replace(volume, `pool: "local"`, `pool: "other"`, 1))
	candidate, err := source.PollFromAccepted(ctx, active)
	if err != nil || !candidate.Fresh || candidate.Snapshot.Revision != rejected {
		t.Fatalf("statically verified candidate: %+v, %v", candidate, err)
	}

	// Replace the rejected branch tip without rewriting active history.
	fixture.git("reset", "--hard", active)
	corrected := fixture.commit("manifests/data.yaml", strings.Replace(volume, `name: "data"`, `name: "corrected"`, 1))
	next, err := source.PollFromAccepted(ctx, active)
	if err != nil || !next.Fresh || !next.Changed || next.Snapshot.Revision != corrected {
		t.Fatalf("corrected revision descending from active history: %+v, %v", next, err)
	}

	// The same advertised hash still needs a history check when the anchor
	// changes to one the cached verification never established.
	diverged, err := source.PollFromAccepted(ctx, rejected)
	if err == nil || diverged.Fresh || diverged.FetchedRevision != corrected {
		t.Fatalf("cached revision accepted against a diverged anchor: %+v, %v", diverged, err)
	}
	unchanged, err := source.PollFromAccepted(ctx, corrected)
	if err != nil || !unchanged.Fresh || unchanged.Changed || unchanged.Snapshot.Revision != corrected {
		t.Fatalf("unchanged active revision: %+v, %v", unchanged, err)
	}

	fixture.git("reset", "--hard", active)
	rewound, err := source.PollFromAccepted(ctx, corrected)
	if err == nil || rewound.Fresh || rewound.FetchedRevision != active || rewound.Snapshot.Revision != corrected {
		t.Fatalf("rewind of active history accepted: %+v, %v", rewound, err)
	}
}

func TestSnapshotRequiresExplicitClusterEnrollment(t *testing.T) {
	snapshot := SnapshotFromFiles("", "lab", [][]byte{[]byte(`{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: data}, spec: {pool: local, placement: {member: node-a}}}`)})
	if _, err := snapshot.Manifests(); err == nil {
		t.Fatal("standalone snapshot accepted placement")
	}
	snapshot.clusterMembers = []string{}
	if _, err := snapshot.Manifests(); err == nil {
		t.Fatal("empty cluster enrollment accepted placement")
	}
	snapshot.clusterMembers = []string{"node-b"}
	if _, err := snapshot.Manifests(); err == nil {
		t.Fatal("unenrolled member accepted")
	}
	snapshot.clusterMembers = []string{"node-a"}
	set, err := snapshot.Manifests()
	if err != nil || len(set.StorageVolumes) != 1 || set.StorageVolumes[0].Spec.Placement.Member != "node-a" {
		t.Fatalf("placement lost: %v", err)
	}
}

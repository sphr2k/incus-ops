package bootstrap

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"

	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/incusapi"
)

type memoryCheckpoints struct {
	raw   []byte
	saves int
}

func (m *memoryCheckpoints) Load(context.Context) ([]byte, error) {
	if m.raw == nil {
		return nil, os.ErrNotExist
	}
	return m.raw, nil
}

func (m *memoryCheckpoints) Save(_ context.Context, raw []byte) error {
	m.raw = append([]byte(nil), raw...)
	m.saves++
	return nil
}

func serverPin(t *testing.T, key *ecdsa.PrivateKey, serial int64) []byte {
	t.Helper()
	template := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "synthetic"},
		NotBefore: time.Unix(0, 0), NotAfter: time.Unix(0, 0).Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func scopeOptions() Options {
	return Options{
		Endpoint: "https://incus.example.test:8443",
		Git:      gitsource.Config{URL: "https://git.example.test/ops.git", Ref: "refs/heads/main", Path: "resources"},
	}
}

func mustScope(t *testing.T, cfg Options, project string, pin []byte) scopeInputs {
	t.Helper()
	scope, err := newScopeInputs(cfg, project, pin)
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

func TestScopeIgnoresEncodingDifferences(t *testing.T) {
	key := newKey(t)
	pin := serverPin(t, key, 1)
	base := mustScope(t, scopeOptions(), "ops", pin)

	variants := map[string]func(*Options, *[]byte){
		"trailing slash":    func(o *Options, _ *[]byte) { o.Endpoint += "/" },
		"upper-case origin": func(o *Options, _ *[]byte) { o.Endpoint = "HTTPS://INCUS.example.test:8443" },
		"stripped PEM":      func(_ *Options, p *[]byte) { *p = []byte(strings.TrimSpace(string(*p))) },
		"CRLF PEM":          func(_ *Options, p *[]byte) { *p = []byte(strings.ReplaceAll(string(*p), "\n", "\r\n")) },
		"reissued same key": func(_ *Options, p *[]byte) { *p = serverPin(t, key, 2) },
	}
	for name, change := range variants {
		cfg, changed := scopeOptions(), append([]byte(nil), pin...)
		change(&cfg, &changed)
		if got := mustScope(t, cfg, "ops", changed); got.target != base.target {
			t.Errorf("%s changed the scope: %v", name, got.target.differences(base.target))
		}
	}
	defaultPort := scopeOptions()
	defaultPort.Endpoint = "https://incus.example.test"
	explicit := defaultPort
	explicit.Endpoint = "https://incus.example.test:443"
	if mustScope(t, defaultPort, "ops", pin).target != mustScope(t, explicit, "ops", pin).target {
		t.Error("the default HTTPS port changed the scope")
	}
}

func TestScopeMismatchNamesComponentWithoutInputs(t *testing.T) {
	pin := serverPin(t, newKey(t), 1)
	stored := checkpoint{Owner: uuid.New(), Epoch: uuid.New(), Target: mustScope(t, scopeOptions(), "ops", pin).target}

	cases := map[string]func(*Options, *string, *[]byte){
		"endpoint":          func(o *Options, _ *string, _ *[]byte) { o.Endpoint = "https://other.example.test:8443" },
		"server public key": func(_ *Options, _ *string, p *[]byte) { *p = serverPin(t, newKey(t), 1) },
		"project":           func(_ *Options, p *string, _ *[]byte) { *p = "other-project" },
		"Git URL":           func(o *Options, _ *string, _ *[]byte) { o.Git.URL = "https://git.example.test/other.git" },
		"Git ref":           func(o *Options, _ *string, _ *[]byte) { o.Git.Ref = "refs/heads/other-ref" },
		"Git path":          func(o *Options, _ *string, _ *[]byte) { o.Git.Path = "other-path" },
		"cluster member":    func(o *Options, _ *string, _ *[]byte) { o.ClusterMember = "other-member" },
	}
	for component, change := range cases {
		cfg, project, current := scopeOptions(), "ops", append([]byte(nil), pin...)
		change(&cfg, &project, &current)
		_, _, err := matchScope(stored, mustScope(t, cfg, project, current))
		var mismatch *ScopeMismatchError
		if !errors.As(err, &mismatch) || len(mismatch.Components) != 1 || mismatch.Components[0] != component {
			t.Fatalf("%s: got %v", component, err)
		}
		for _, secret := range []string{"other.example.test", "other-project", "other.git", "other-ref", "other-path", "other-member", "BEGIN"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("%s: the error includes an input: %v", component, err)
			}
		}
		if !strings.Contains(err.Error(), component) || !strings.Contains(err.Error(), stored.scopeFingerprint()) {
			t.Fatalf("%s: the error does not name the component and stored scope: %v", component, err)
		}
	}
}

// A version 1 checkpoint hashed the raw PEM. Matching inputs upgrade it to
// the versioned scope; the raw inputs of the 2026-12 import are still accepted.
func TestLegacyCheckpointUpgradesWhenInputsMatch(t *testing.T) {
	pin := serverPin(t, newKey(t), 1)
	cfg := scopeOptions()
	scope := mustScope(t, cfg, "ops", pin)
	want := checkpointExpectation{
		state:         checkpoint{Binding: "v2-binding", Target: scope.target, Revision: strings.Repeat("a", 40), Broker: "broker", Reconciler: "reconciler"},
		legacyBinding: "v1-binding",
		scope:         &scope,
	}
	legacy := checkpoint{Owner: uuid.New(), Epoch: uuid.New(), Binding: "v1-binding", Scope: legacyCheckpointScope(cfg, "ops", pin),
		Revision: want.state.Revision, Broker: "broker", Reconciler: "reconciler", Authorized: true}
	raw, _ := json.Marshal(legacy)
	store := &memoryCheckpoints{raw: raw}

	state, err := loadStoredCheckpoint(t.Context(), store, want)
	if err != nil {
		t.Fatal(err)
	}
	if store.saves != 1 || state.Scope != "" || state.Target != scope.target || state.Binding != "v2-binding" ||
		state.Owner != legacy.Owner || state.Epoch != legacy.Epoch || !state.Authorized {
		t.Fatalf("legacy checkpoint did not upgrade in place: %+v", state)
	}
	again, err := loadStoredCheckpoint(t.Context(), store, want)
	if err != nil || again != state || store.saves != 1 {
		t.Fatalf("upgraded checkpoint is not stable: %v", err)
	}

	legacy.Scope = legacyCheckpointScope(cfg, "ops", serverPin(t, newKey(t), 1))
	raw, _ = json.Marshal(legacy)
	_, err = loadStoredCheckpoint(t.Context(), &memoryCheckpoints{raw: raw}, want)
	var mismatch *ScopeMismatchError
	if !errors.As(err, &mismatch) || mismatch.Version != 1 || mismatch.Fingerprint != legacy.Scope {
		t.Fatalf("changed legacy pin: got %v", err)
	}
}

func TestCheckpointRejectsMalformedScope(t *testing.T) {
	scope := mustScope(t, scopeOptions(), "ops", serverPin(t, newKey(t), 1))
	both := checkpoint{Owner: uuid.New(), Epoch: uuid.New(), Scope: scope.legacyScope, Target: scope.target}
	if _, _, err := matchScope(both, scope); err == nil {
		t.Fatal("a checkpoint with both scope versions was accepted")
	}
	future := both
	future.Scope, future.Target.Version = "", TargetScopeVersion+1
	if _, _, err := matchScope(future, scope); err == nil {
		t.Fatal("an unknown scope version was accepted")
	}
	if _, err := newScopeInputs(Options{Endpoint: "http://incus.example.test"}, "ops", nil); err == nil {
		t.Fatal("a non-HTTPS endpoint was accepted")
	}
}

// A changed scope rebinds only after the live handoff verifies. Without a
// verified handoff the provider reports the mismatch and writes nothing.
func TestHandoffRebindRequiresVerifiedHandoff(t *testing.T) {
	dir := t.TempDir()
	pinPath := filepath.Join(dir, "server.crt")
	if err := os.WriteFile(pinPath, serverPin(t, newKey(t), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := checkpoint{Owner: uuid.New(), Epoch: uuid.New(), Binding: "binding", Scope: strings.Repeat("c", 64),
		Revision: strings.Repeat("a", 40), Broker: "broker", Reconciler: "reconciler", Authorized: true}
	cfg := scopeOptions()
	cfg.ServerCert = pinPath

	// The live verification cannot run without client credentials.
	raw, _ := json.Marshal(stale)
	store := &memoryCheckpoints{raw: raw}
	cfg.Checkpoints = store
	_, err := HandoffStatus(t.Context(), cfg, "ops", stale.Revision)
	var mismatch *ScopeMismatchError
	if !errors.As(err, &mismatch) || !strings.Contains(err.Error(), stale.Scope) || !strings.Contains(err.Error(), "cannot rebind") || store.saves != 0 {
		t.Fatalf("rebound without a verified handoff: %v", err)
	}

	stale.Authorized, stale.PlanOnly = false, true
	raw, _ = json.Marshal(stale)
	store = &memoryCheckpoints{raw: raw}
	cfg.Checkpoints = store
	if done, err := HandoffStatus(t.Context(), cfg, "ops", stale.Revision); done || err != nil || store.saves != 0 {
		t.Fatalf("a plan reservation was rebound or blocked the plan: %v %v", done, err)
	}
}

func TestReconcilerSourceMatchesBootstrapEntrypoint(t *testing.T) {
	cfg, owner := scopeOptions(), uuid.New()
	args := []string{"/ko-app/incus-ops", "reconcile", "run", "-controller-id", owner.String(), "-project", "ops",
		"-url", cfg.Git.URL, "-ref", cfg.Git.Ref, "-path", cfg.Git.Path, "-apply"}
	if !reconcilerSourceMatches(shellquote.Join(args...), cfg, "ops", owner) {
		t.Fatal("the bootstrap entrypoint did not match")
	}
	member := cfg
	member.ClusterMember = "node-a"
	if !reconcilerSourceMatches(shellquote.Join(append(args, "-cluster-member", "node-a")...), member, "ops", owner) ||
		reconcilerSourceMatches(shellquote.Join(args...), member, "ops", owner) {
		t.Fatal("the member scope did not match the entrypoint")
	}
	for name, mutate := range map[string]func([]string) []string{
		"other ref":      func(a []string) []string { a[10] = "refs/heads/other"; return a },
		"other owner":    func(a []string) []string { a[4] = uuid.NewString(); return a },
		"duplicate path": func(a []string) []string { return append(a, "-path", cfg.Git.Path) },
		"missing url":    func(a []string) []string { return append(a[:7], a[9:]...) },
		"other member":   func(a []string) []string { return append(a, "-cluster-member", "node-b") },
	} {
		changed := mutate(append([]string(nil), args...))
		if reconcilerSourceMatches(shellquote.Join(changed...), cfg, "ops", owner) {
			t.Errorf("%s matched", name)
		}
	}
}

// A plan reservation owns no Incus resources, so a new plan supersedes it
// after a scope input changed. An authorized checkpoint keeps failing.
func TestPlanReservationSupersededAfterScopeChange(t *testing.T) {
	cfg := scopeOptions()
	old := mustScope(t, cfg, "ops", serverPin(t, newKey(t), 1))
	current := mustScope(t, cfg, "ops", serverPin(t, newKey(t), 1))
	stored := checkpoint{Owner: uuid.New(), Epoch: uuid.New(), Binding: "b", Target: old.target, PlanOnly: true}
	raw, _ := json.Marshal(stored)
	store := &memoryCheckpoints{raw: raw}
	want := checkpointExpectation{state: checkpoint{Binding: "b", Target: current.target, PlanOnly: true}, scope: &current}
	state, err := loadStoredCheckpoint(t.Context(), store, want)
	if err != nil || state.Owner == stored.Owner || state.Target != current.target || store.saves != 1 {
		t.Fatalf("plan reservation was not superseded: %v", err)
	}
	stored.PlanOnly, stored.Authorized = false, true
	raw, _ = json.Marshal(stored)
	want.state.PlanOnly = false
	var mismatch *ScopeMismatchError
	if _, err := loadStoredCheckpoint(t.Context(), &memoryCheckpoints{raw: raw}, want); !errors.As(err, &mismatch) {
		t.Fatalf("an authorized checkpoint was superseded: %v", err)
	}
}

func TestHandoffProbeFollowsOwnedReconcilerTransport(t *testing.T) {
	owner, member := uuid.New(), uuid.New()
	command := incusapi.BootstrapBinary + " reconcile run"
	if probe, err := liveBrokerControlProbe(command+" -control-dir /ops-broker-control", owner); probe != nil || err != nil {
		t.Fatalf("legacy role should use Unix readiness: %v, %v", probe, err)
	}

	pinned := command + " -control-url=https://broker.example.test:7443 -control-deployment " + owner.String() +
		" -control-member " + member.String() + " -control-self-signed-key /ops-certs/incus-ops-control/reconciler.key" +
		" -control-broker-pin " + strings.Repeat("a", 64)
	probe, err := liveBrokerControlProbe(pinned, owner)
	if err != nil || probe == nil || !probe.SelfSigned || probe.Member != member ||
		probe.KeyPath != "/ops-certs/incus-ops-control/reconciler.key" {
		t.Fatalf("upgraded role should use its pinned readiness probe: %v, %v", probe, err)
	}

	for _, bad := range []string{
		command,
		pinned + " -control-dir /ops-broker-control",
		pinned + " -control-tls-key /ops-inputs/old.key",
		pinned + " -control-broker-pin",
		pinned + " -control-url https://another.example.test:7443",
		strings.Replace(pinned, owner.String(), uuid.NewString(), 1),
	} {
		if probe, err := liveBrokerControlProbe(bad, owner); err == nil || probe != nil {
			t.Fatalf("ambiguous or foreign transport was accepted: %v, %v", probe, err)
		}
	}
}

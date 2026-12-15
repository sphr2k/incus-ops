package bootstrap

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/managementplan"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// CheckpointStore persists the bootstrap identity and authorization across
// process boundaries. Callers supplying a store must serialize Apply calls
// for the same target. Save must durably commit before returning success.
type CheckpointStore interface {
	// Load returns an error matching os.ErrNotExist for an unused checkpoint.
	Load(context.Context) ([]byte, error)
	Save(context.Context, []byte) error
}

const (
	checkpointFile = "bootstrap.json"
	// MaxCheckpointSize bounds every checkpoint store.
	MaxCheckpointSize = 4096
	// TargetScopeVersion identifies the per-component scope format.
	TargetScopeVersion = 2
)

type fileCheckpointStore struct {
	root *os.Root
}

func (s fileCheckpointStore) Load(context.Context) ([]byte, error) {
	return policy.ReadFile(s.root, checkpointFile, MaxCheckpointSize)
}

func (s fileCheckpointStore) Save(_ context.Context, raw []byte) error {
	return policy.WriteFile(s.root, checkpointFile, raw, 0600)
}

// targetScope binds a checkpoint to one target and Git source. Each field is
// a domain-separated digest of one normalized input, so a mismatch names the
// differing input without storing or printing the input itself.
type targetScope struct {
	Version   int
	Endpoint  string
	ServerKey string
	Project   string
	GitURL    string
	GitRef    string
	GitPath   string
	// Member is the cluster member a member-scoped deployment targets.
	Member string
}

// scopeInputs holds the normalized inputs and the legacy encodings that a
// version 1 checkpoint was computed from.
type scopeInputs struct {
	target      targetScope
	legacyScope string
}

func newScopeInputs(cfg Options, project string, pin []byte) (scopeInputs, error) {
	endpoint, err := normalizeEndpoint(cfg.Endpoint)
	if err != nil {
		return scopeInputs{}, err
	}
	key, err := serverKeyDigest(pin)
	if err != nil {
		return scopeInputs{}, err
	}
	return scopeInputs{
		target: targetScope{
			Version:   TargetScopeVersion,
			Endpoint:  scopeDigest("endpoint", endpoint),
			ServerKey: key,
			Project:   scopeDigest("project", project),
			GitURL:    scopeDigest("git-url", cfg.Git.URL),
			GitRef:    scopeDigest("git-ref", cfg.Git.Ref),
			GitPath:   scopeDigest("git-path", cfg.Git.Path),
			Member:    scopeDigest("cluster-member", cfg.ClusterMember),
		},
		legacyScope: legacyCheckpointScope(cfg, project, pin),
	}, nil
}

func scopeDigest(component, value string) string {
	sum := sha256.Sum256([]byte("incus-ops/bootstrap-scope/v2\x00" + component + "\x00" + value))
	return hex.EncodeToString(sum[:])
}

// normalizeEndpoint accepts only an HTTPS origin and removes encoding
// differences that do not change the server being addressed.
func normalizeEndpoint(raw string) (string, error) {
	endpoint, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(endpoint.Scheme, "https") || endpoint.Host == "" || endpoint.User != nil ||
		(endpoint.Path != "" && endpoint.Path != "/") || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return "", errors.New("the Incus endpoint must be an HTTPS origin")
	}
	port := endpoint.Port()
	if port == "" {
		port = "443"
	}
	return "https://" + net.JoinHostPort(strings.ToLower(endpoint.Hostname()), port), nil
}

// serverKeyDigest identifies the pinned server by its public key, so a
// reissued certificate or a different PEM encoding keeps the scope.
func serverKeyDigest(pin []byte) (string, error) {
	block, _ := pem.Decode(pin)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", errors.New("the Incus server pin is not a PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return "", errors.New("the Incus server pin is not a valid certificate")
	}
	return scopeDigest("server-key", hex.EncodeToString(cert.RawSubjectPublicKeyInfo)), nil
}

// differences names the scope components that differ, in input order.
func (s targetScope) differences(other targetScope) []string {
	var names []string
	for _, field := range []struct {
		name        string
		left, right string
	}{
		{"endpoint", s.Endpoint, other.Endpoint},
		{"server public key", s.ServerKey, other.ServerKey},
		{"project", s.Project, other.Project},
		{"Git URL", s.GitURL, other.GitURL},
		{"Git ref", s.GitRef, other.GitRef},
		{"Git path", s.GitPath, other.GitPath},
		{"cluster member", s.Member, other.Member},
	} {
		if field.left != field.right {
			names = append(names, field.name)
		}
	}
	return names
}

func (s targetScope) valid() bool {
	if s.Version != TargetScopeVersion {
		return false
	}
	for _, value := range []string{s.Endpoint, s.ServerKey, s.Project, s.GitURL, s.GitRef, s.GitPath, s.Member} {
		if !policy.ValidDigest(value) {
			return false
		}
	}
	return true
}

// scopeFingerprint identifies the stored scope in a mismatch report.
func (c checkpoint) scopeFingerprint() string {
	if c.Target == (targetScope{}) {
		return c.Scope
	}
	raw, _ := json.Marshal(c.Target)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ScopeMismatchError reports which scope components differ. It never
// includes the inputs. A version 1 checkpoint stores one opaque digest and
// cannot name the component.
type ScopeMismatchError struct {
	Version     int
	Components  []string
	Fingerprint string
}

func (e *ScopeMismatchError) Error() string {
	if e.Version < TargetScopeVersion {
		return fmt.Sprintf("bootstrap checkpoint belongs to a different target or source: the version 1 scope %s "+
			"does not match the current inputs and cannot name the differing component", e.Fingerprint)
	}
	return fmt.Sprintf("bootstrap checkpoint belongs to a different target or source: %s differ from scope %s",
		strings.Join(e.Components, ", "), e.Fingerprint)
}

// matchScope compares a stored checkpoint with the current inputs. A version
// 1 checkpoint whose legacy digest still matches upgrades to version 2.
func matchScope(state checkpoint, inputs scopeInputs) (checkpoint, bool, error) {
	if state.Target == (targetScope{}) {
		if state.Scope == "" {
			return state, false, errors.New("bootstrap checkpoint has no target scope")
		}
		if state.Scope != inputs.legacyScope {
			return state, false, &ScopeMismatchError{Version: 1, Fingerprint: state.scopeFingerprint()}
		}
		state.Scope, state.Target = "", inputs.target
		return state, true, nil
	}
	if state.Scope != "" || !state.Target.valid() {
		return state, false, errors.New("bootstrap checkpoint is invalid")
	}
	if names := state.Target.differences(inputs.target); len(names) != 0 {
		return state, false, &ScopeMismatchError{Version: state.Target.Version, Components: names, Fingerprint: state.scopeFingerprint()}
	}
	return state, false, nil
}

func decodeCheckpoint(raw []byte) (checkpoint, error) {
	var state checkpoint
	if policy.DecodeStrict(raw, &state) != nil || state.Owner == uuid.Nil || state.Epoch == uuid.Nil ||
		(state.PlanOnly && state.Authorized) {
		return checkpoint{}, errors.New("bootstrap checkpoint is invalid")
	}
	return state, nil
}

// checkpointExpectation is the checkpoint the current inputs authorize.
// scope is nil for an unscoped local checkpoint directory.
type checkpointExpectation struct {
	state         checkpoint
	legacyBinding string
	scope         *scopeInputs
}

func loadStoredCheckpoint(ctx context.Context, store CheckpointStore, want checkpointExpectation) (checkpoint, error) {
	expected := want.state
	raw, err := store.Load(ctx)
	if errors.Is(err, os.ErrNotExist) {
		expected.Owner, expected.Epoch = uuid.New(), uuid.New()
		return expected, saveStoredCheckpoint(ctx, store, expected)
	}
	if err != nil {
		return checkpoint{}, errors.New("bootstrap checkpoint is invalid")
	}
	state, err := decodeCheckpoint(raw)
	if err != nil {
		return checkpoint{}, err
	}
	changed := false
	if want.scope != nil {
		var mismatch *ScopeMismatchError
		state, changed, err = matchScope(state, *want.scope)
		// A plan reservation owns no Incus resources yet, so a new review
		// supersedes it even when the target inputs changed.
		if errors.As(err, &mismatch) && expected.PlanOnly && state.PlanOnly {
			expected.Owner, expected.Epoch = uuid.New(), uuid.New()
			return expected, saveStoredCheckpoint(ctx, store, expected)
		}
		if err != nil {
			return checkpoint{}, err
		}
	} else if state.Scope != "" || state.Target != (targetScope{}) {
		return checkpoint{}, errors.New("bootstrap checkpoint belongs to a different target or source")
	}
	// The version 1 binding hashed the raw PEM pin. An unchanged legacy
	// binding carries over to the normalized binding of the same review.
	if want.legacyBinding != "" && state.Binding == want.legacyBinding && expected.Binding != want.legacyBinding {
		state.Binding, changed = expected.Binding, true
	}
	if state.Binding != expected.Binding || state.Revision != expected.Revision ||
		state.Broker != expected.Broker || state.Reconciler != expected.Reconciler {
		// Planning has reserved identities locally but has created no Incus
		// resources. A new review can supersede an earlier plan reservation.
		if expected.PlanOnly && state.PlanOnly {
			expected.Owner, expected.Epoch = uuid.New(), uuid.New()
			return expected, saveStoredCheckpoint(ctx, store, expected)
		}
		// Name a rename or removal of a role that this checkpoint created.
		if err := managementplan.NameChangeError(managementplan.Names{Reconciler: state.Reconciler, Broker: state.Broker}.
			Changes(managementplan.Names{Reconciler: expected.Reconciler, Broker: expected.Broker})); err != nil && state.Reconciler != "" && state.Broker != "" {
			return checkpoint{}, fmt.Errorf("bootstrap checkpoint does not match the declared management roles: %w", err)
		}
		return checkpoint{}, errors.New("bootstrap checkpoint does not match the authorized target, source and revision")
	}
	if changed {
		return state, saveStoredCheckpoint(ctx, store, state)
	}
	return state, nil
}

// reservePlan is the only write of a bootstrap preview. It loads the
// checkpoint for the review or, if there is none, reserves a local
// PlanOnly checkpoint with a new owner and epoch, so that the plan digest
// binds the identities that apply will use. A later review supersedes a
// reservation; it never replaces a checkpoint that apply has used. The
// reservation owns no Incus resource and is written only to the checkpoint
// store, never to Incus.
func reservePlan(ctx context.Context, store CheckpointStore, want checkpointExpectation) (checkpoint, error) {
	want.state.PlanOnly = true
	return loadStoredCheckpoint(ctx, store, want)
}

func saveStoredCheckpoint(ctx context.Context, store CheckpointStore, state checkpoint) error {
	raw, err := json.Marshal(state)
	if err != nil || len(raw) > MaxCheckpointSize || store.Save(ctx, raw) != nil {
		return errors.New("cannot persist the bootstrap checkpoint")
	}
	return nil
}

// legacyCheckpointScope is the version 1 scope. It hashed the raw PEM text,
// so a reissued certificate or a re-encoded PEM produced a different scope.
func legacyCheckpointScope(cfg Options, project string, pin []byte) string {
	value := sha256.Sum256([]byte(strings.Join([]string{
		cfg.Endpoint, string(pin), project, cfg.Git.URL, cfg.Git.Ref, cfg.Git.Path,
	}, "\x00")))
	return hex.EncodeToString(value[:])
}

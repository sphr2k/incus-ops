// Package cutover implements preflight verification, checksummed restorable
// checkpoints, offline state transition rehearsal, and revocation-preserving
// rollback fences for the ADR-032 unified management and material cutover (#334).
package cutover

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/policy"
)

var (
	ErrPreflightFailed              = errors.New("cutover preflight failed")
	ErrWriterNotFenced              = errors.New("old writer must be paused with zero pending operations before cutover")
	ErrLegacyMountPresent           = errors.New("target broker configuration still references retired legacy mounts or transport")
	ErrCheckpointCorrupt            = errors.New("cutover checkpoint failed integrity verification")
	ErrClonedBrokerState            = errors.New("added member broker cannot clone the original broker state")
	ErrRollbackWouldLoseRevocations = errors.New("rollback rejected: checkpoint would lose newer broker revocations or high-water state")
)

const checkpointManifestFile = "checkpoint.json"

// BrokerState mirrors the exact durable high-water.json format persisted by
// internal/broker (embedded policy.Revision with top-level epoch/generation/hash
// and base64-encoded Policy bytes). It never contains secret material bytes.
type BrokerState struct {
	Version int `json:"version"`
	policy.Revision
	Bindings  map[string]string `json:"bindings"`
	Retired   map[string]bool   `json:"retired"`
	Transport string            `json:"transport,omitempty"`
	Policy    []byte            `json:"policy,omitempty"`
}

func LoadBrokerState(path string) (BrokerState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return BrokerState{}, err
	}
	var st BrokerState
	if err := json.Unmarshal(raw, &st); err != nil {
		return BrokerState{}, err
	}
	if st.Version != policy.Version || st.Epoch == uuid.Nil {
		return BrokerState{}, ErrPreflightFailed
	}
	if st.Bindings == nil {
		st.Bindings = map[string]string{}
	}
	if st.Retired == nil {
		st.Retired = map[string]bool{}
	}
	return st, nil
}

// TargetTopology describes the post-cutover runtime wiring for validation.
type TargetTopology struct {
	ReleaseDigest        string
	ReconcilerRole       string
	BrokerRole           string
	ReconcilerCredsDir   string
	CertStorageDir       string
	BrokerTCPListen      string
	BrokerControlDir     string // must be empty after cutover
	BrokerCredentialsDir string // must be empty after cutover
	BrokerTokenFile      string // must be empty after cutover
	BrokerCertExportDir  string // must be empty after cutover
}

// PreflightInput captures the observed pre-cutover state required to authorize
// a transition.
type PreflightInput struct {
	DeploymentID      uuid.UUID
	OriginalMemberID  uuid.UUID
	AcceptedRevision  string
	OldWriterPaused   bool
	PendingOperations int
	JournalPath       string
	BrokerStatePath   string
	CertStorageDir    string
	Target            TargetTopology
}

// PreflightReport summarizes verified pre-cutover facts (metadata only).
type PreflightReport struct {
	DeploymentID     uuid.UUID
	OriginalMemberID uuid.UUID
	AcceptedRevision string
	BrokerEpoch      uuid.UUID
	BrokerGeneration uint64
	ActiveBindings   int
	RetiredBindings  int
}

// Preflight checks single-writer fencing, exact role/release identities,
// intact durable state, private CertMagic retention, and removal of retired
// legacy broker mounts/sockets in the target topology.
func Preflight(in PreflightInput) (PreflightReport, error) {
	if in.DeploymentID == uuid.Nil || in.OriginalMemberID == uuid.Nil || in.AcceptedRevision == "" {
		return PreflightReport{}, ErrPreflightFailed
	}
	if !in.OldWriterPaused || in.PendingOperations != 0 {
		return PreflightReport{}, ErrWriterNotFenced
	}
	if in.Target.ReleaseDigest == "" || in.Target.ReconcilerRole == "" || in.Target.BrokerRole == "" ||
		in.Target.ReconcilerRole == in.Target.BrokerRole || in.Target.BrokerTCPListen == "" {
		return PreflightReport{}, ErrPreflightFailed
	}
	if in.Target.BrokerControlDir != "" || in.Target.BrokerCredentialsDir != "" ||
		in.Target.BrokerTokenFile != "" || in.Target.BrokerCertExportDir != "" {
		return PreflightReport{}, ErrLegacyMountPresent
	}
	if in.Target.ReconcilerCredsDir != "" && !filepath.IsAbs(in.Target.ReconcilerCredsDir) {
		return PreflightReport{}, ErrPreflightFailed
	}
	if _, err := os.Stat(in.JournalPath); err != nil {
		return PreflightReport{}, ErrPreflightFailed
	}
	st, err := LoadBrokerState(in.BrokerStatePath)
	if err != nil {
		return PreflightReport{}, ErrPreflightFailed
	}
	if in.CertStorageDir != "" {
		info, err := os.Stat(in.CertStorageDir)
		if err != nil || !info.IsDir() {
			return PreflightReport{}, ErrPreflightFailed
		}
	}
	return PreflightReport{
		DeploymentID:     in.DeploymentID,
		OriginalMemberID: in.OriginalMemberID,
		AcceptedRevision: in.AcceptedRevision,
		BrokerEpoch:      st.Epoch,
		BrokerGeneration: st.Generation,
		ActiveBindings:   len(st.Bindings),
		RetiredBindings:  len(st.Retired),
	}, nil
}

// Checkpoint records checksummed copies of the durable pre-cutover state so a
// compatible rollback can be verified before restoration.
type Checkpoint struct {
	CreatedAt        time.Time         `json:"createdAt"`
	DeploymentID     uuid.UUID         `json:"deploymentId"`
	OriginalMemberID uuid.UUID         `json:"originalMemberId"`
	AcceptedRevision string            `json:"acceptedRevision"`
	BrokerEpoch      uuid.UUID         `json:"brokerEpoch"`
	BrokerGeneration uint64            `json:"brokerGeneration"`
	BrokerHash       string            `json:"brokerHash"`
	RetiredBindings  []string          `json:"retiredBindings"`
	Files            map[string]string `json:"files"` // relative filename -> sha256 hex
}

// CreateCheckpoint copies the journal and broker state into checkpointDir with
// SHA-256 integrity digests. It never modifies the source files.
func CreateCheckpoint(in PreflightInput, checkpointDir string) (Checkpoint, error) {
	if _, err := Preflight(in); err != nil {
		return Checkpoint{}, err
	}
	if err := os.MkdirAll(checkpointDir, 0o700); err != nil {
		return Checkpoint{}, err
	}
	st, err := LoadBrokerState(in.BrokerStatePath)
	if err != nil {
		return Checkpoint{}, err
	}
	files := make(map[string]string, 2)
	for name, src := range map[string]string{
		"journal.db":        in.JournalPath,
		"broker-state.json": in.BrokerStatePath,
	} {
		sum, err := copyAndHash(src, filepath.Join(checkpointDir, name))
		if err != nil {
			return Checkpoint{}, err
		}
		files[name] = sum
	}
	retired := slices.Sorted(maps.Keys(st.Retired))
	cp := Checkpoint{
		CreatedAt:        time.Now().UTC(),
		DeploymentID:     in.DeploymentID,
		OriginalMemberID: in.OriginalMemberID,
		AcceptedRevision: in.AcceptedRevision,
		BrokerEpoch:      st.Epoch,
		BrokerGeneration: st.Generation,
		BrokerHash:       st.Hash,
		RetiredBindings:  retired,
		Files:            files,
	}
	raw, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return Checkpoint{}, err
	}
	if err := os.WriteFile(filepath.Join(checkpointDir, checkpointManifestFile), raw, 0o600); err != nil {
		return Checkpoint{}, err
	}
	return cp, nil
}

// VerifyCheckpoint loads checkpoint.json and verifies every recorded SHA-256
// digest against the files in checkpointDir.
func VerifyCheckpoint(checkpointDir string) (Checkpoint, error) {
	raw, err := os.ReadFile(filepath.Join(checkpointDir, checkpointManifestFile))
	if err != nil {
		return Checkpoint{}, ErrCheckpointCorrupt
	}
	var cp Checkpoint
	if err := json.Unmarshal(raw, &cp); err != nil || cp.DeploymentID == uuid.Nil || cp.BrokerEpoch == uuid.Nil || len(cp.Files) == 0 {
		return Checkpoint{}, ErrCheckpointCorrupt
	}
	for name, want := range cp.Files {
		got, err := hashFile(filepath.Join(checkpointDir, name))
		if err != nil || got != want {
			return Checkpoint{}, ErrCheckpointCorrupt
		}
	}
	return cp, nil
}

// ValidateAddedMemberState ensures any newly enrolled member initializes fresh
// independent broker state with its own epoch rather than cloning the original
// member's state or epoch.
func ValidateAddedMemberState(original Checkpoint, added BrokerState) error {
	if added.Epoch == uuid.Nil || added.Epoch == original.BrokerEpoch {
		return ErrClonedBrokerState
	}
	if added.Generation != 0 || len(added.Bindings) != 0 || len(added.Retired) != 0 {
		return ErrClonedBrokerState
	}
	return nil
}

// ValidateRollback enforces the ADR-032 revocation fence: an older checkpoint
// cannot be restored over a broker state that has advanced its generation or
// recorded newer revocations.
func ValidateRollback(cp Checkpoint, current BrokerState) error {
	if cp.BrokerEpoch != current.Epoch {
		return ErrRollbackWouldLoseRevocations
	}
	if current.Generation > cp.BrokerGeneration {
		return ErrRollbackWouldLoseRevocations
	}
	cpRetired := make(map[string]bool, len(cp.RetiredBindings))
	for _, id := range cp.RetiredBindings {
		cpRetired[id] = true
	}
	for id, retired := range current.Retired {
		if retired && !cpRetired[id] {
			return ErrRollbackWouldLoseRevocations
		}
	}
	return nil
}

// RestoreCheckpoint verifies checkpoint integrity and the revocation fence
// before restoring journal and broker state to their target paths.
func RestoreCheckpoint(checkpointDir, targetJournalPath, targetBrokerStatePath string) error {
	cp, err := VerifyCheckpoint(checkpointDir)
	if err != nil {
		return err
	}
	current, err := LoadBrokerState(targetBrokerStatePath)
	switch {
	case err == nil:
		if err := ValidateRollback(cp, current); err != nil {
			return err
		}
	case errors.Is(err, os.ErrNotExist):
		// Explicitly restoring to an empty/missing target state path.
	default:
		// Fail closed: unreadable or malformed live broker state cannot prove
		// that restoring an older checkpoint preserves newer revocations.
		return ErrRollbackWouldLoseRevocations
	}
	if _, err := copyAndHash(filepath.Join(checkpointDir, "journal.db"), targetJournalPath); err != nil {
		return err
	}
	if _, err := copyAndHash(filepath.Join(checkpointDir, "broker-state.json"), targetBrokerStatePath); err != nil {
		return err
	}
	return nil
}

func copyAndHash(src, dst string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		_ = out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

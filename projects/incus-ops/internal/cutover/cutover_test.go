package cutover

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func writeBrokerState(t *testing.T, path string, st BrokerState) {
	t.Helper()
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStandaloneCutoverPreflightCheckpointAndRehearsal(t *testing.T) {
	work := t.TempDir()
	journalPath := filepath.Join(work, "journal.db")
	brokerStatePath := filepath.Join(work, "state.json")
	certStorageDir := filepath.Join(work, "certmagic")
	checkpointDir := filepath.Join(work, "checkpoint")

	if err := os.WriteFile(journalPath, []byte("synthetic-journal-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(certStorageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certStorageDir, "account.key"), []byte("private-acme-key"), 0o600); err != nil {
		t.Fatal(err)
	}

	epoch := uuid.New()
	origState := BrokerState{
		Version:   policy.Version,
		Revision:  policy.Revision{Epoch: epoch, Generation: 3, Hash: strings.Repeat("a", 64)},
		Bindings:  map[string]string{"b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": strings.Repeat("1", 64)},
		Retired:   map[string]bool{"b-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": true},
		Transport: "rpc",
	}
	writeBrokerState(t, brokerStatePath, origState)

	in := PreflightInput{
		DeploymentID:      uuid.New(),
		OriginalMemberID:  uuid.New(),
		AcceptedRevision:  strings.Repeat("f", 40),
		OldWriterPaused:   true,
		PendingOperations: 0,
		JournalPath:       journalPath,
		BrokerStatePath:   brokerStatePath,
		CertStorageDir:    certStorageDir,
		Target: TargetTopology{
			ReleaseDigest:      "sha256:" + strings.Repeat("c", 64),
			ReconcilerRole:     "ops-reconcile",
			BrokerRole:         "ops-broker",
			ReconcilerCredsDir: "/ops-credentials",
			CertStorageDir:     certStorageDir,
			BrokerTCPListen:    "10.0.0.10:8443",
		},
	}

	// Single-writer fence rejects running old writer or pending operations.
	unpaused := in
	unpaused.OldWriterPaused = false
	if _, err := Preflight(unpaused); !errors.Is(err, ErrWriterNotFenced) {
		t.Fatalf("expected ErrWriterNotFenced for active writer, got %v", err)
	}
	pending := in
	pending.PendingOperations = 1
	if _, err := Preflight(pending); !errors.Is(err, ErrWriterNotFenced) {
		t.Fatalf("expected ErrWriterNotFenced for pending ops, got %v", err)
	}

	// Retired legacy broker mounts/sockets in target topology are rejected.
	legacyExport := in
	legacyExport.Target.BrokerCertExportDir = "/ops-cert-export"
	if _, err := Preflight(legacyExport); !errors.Is(err, ErrLegacyMountPresent) {
		t.Fatalf("expected ErrLegacyMountPresent for broker cert export mount, got %v", err)
	}
	legacyCreds := in
	legacyCreds.Target.BrokerCredentialsDir = "/ops-credentials"
	if _, err := Preflight(legacyCreds); !errors.Is(err, ErrLegacyMountPresent) {
		t.Fatalf("expected ErrLegacyMountPresent for broker credentials mount, got %v", err)
	}
	legacyUnix := in
	legacyUnix.Target.BrokerControlDir = "/ops-broker-control"
	if _, err := Preflight(legacyUnix); !errors.Is(err, ErrLegacyMountPresent) {
		t.Fatalf("expected ErrLegacyMountPresent for broker control dir, got %v", err)
	}

	// Valid preflight + checksummed checkpoint creation and verification.
	report, err := Preflight(in)
	if err != nil || report.BrokerEpoch != epoch || report.BrokerGeneration != 3 || report.RetiredBindings != 1 {
		t.Fatalf("unexpected preflight report: %+v err=%v", report, err)
	}
	cp, err := CreateCheckpoint(in, checkpointDir)
	if err != nil {
		t.Fatalf("CreateCheckpoint failed: %v", err)
	}
	verified, err := VerifyCheckpoint(checkpointDir)
	if err != nil || verified.BrokerEpoch != epoch || len(verified.RetiredBindings) != 1 {
		t.Fatalf("VerifyCheckpoint failed: %+v err=%v", verified, err)
	}

	// New member broker must initialize independent state; cloning original state is rejected.
	if err := ValidateAddedMemberState(cp, origState); !errors.Is(err, ErrClonedBrokerState) {
		t.Fatalf("expected ErrClonedBrokerState for cloned original state, got %v", err)
	}
	freshMember := BrokerState{
		Version:  policy.Version,
		Revision: policy.Revision{Epoch: uuid.New(), Generation: 0},
		Bindings: map[string]string{},
		Retired:  map[string]bool{},
	}
	if err := ValidateAddedMemberState(cp, freshMember); err != nil {
		t.Fatalf("valid fresh added member rejected: %v", err)
	}

	// Tampering with a checkpointed file fails verification.
	if err := os.WriteFile(filepath.Join(checkpointDir, "journal.db"), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCheckpoint(checkpointDir); !errors.Is(err, ErrCheckpointCorrupt) {
		t.Fatalf("expected ErrCheckpointCorrupt after tampering, got %v", err)
	}
}

func TestRollbackPreservesRevocationsAndRejectsDowngradeOverNewerRevocations(t *testing.T) {
	work := t.TempDir()
	journalPath := filepath.Join(work, "journal.db")
	brokerStatePath := filepath.Join(work, "state.json")
	checkpointDir := filepath.Join(work, "checkpoint")

	if err := os.WriteFile(journalPath, []byte("journal-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	epoch := uuid.New()
	origState := BrokerState{
		Version:   policy.Version,
		Revision:  policy.Revision{Epoch: epoch, Generation: 2, Hash: strings.Repeat("a", 64)},
		Bindings:  map[string]string{"b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": strings.Repeat("1", 64)},
		Retired:   map[string]bool{"b-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": true},
		Transport: "rpc",
	}
	writeBrokerState(t, brokerStatePath, origState)

	in := PreflightInput{
		DeploymentID:     uuid.New(),
		OriginalMemberID: uuid.New(),
		AcceptedRevision: strings.Repeat("f", 40),
		OldWriterPaused:  true,
		JournalPath:      journalPath,
		BrokerStatePath:  brokerStatePath,
		Target: TargetTopology{
			ReleaseDigest:   "sha256:" + strings.Repeat("c", 64),
			ReconcilerRole:  "ops-reconcile",
			BrokerRole:      "ops-broker",
			BrokerTCPListen: "10.0.0.10:8443",
		},
	}
	if _, err := CreateCheckpoint(in, checkpointDir); err != nil {
		t.Fatal(err)
	}

	// Compatible rollback when no newer revocations/generations occurred succeeds.
	if err := RestoreCheckpoint(checkpointDir, journalPath, brokerStatePath); err != nil {
		t.Fatalf("compatible rollback failed: %v", err)
	}

	// Simulate post-cutover revocation advancing generation and adding a retired binding.
	newerState := BrokerState{
		Version:  policy.Version,
		Revision: policy.Revision{Epoch: epoch, Generation: 3, Hash: strings.Repeat("d", 64)},
		Bindings: map[string]string{},
		Retired: map[string]bool{
			"b-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": true,
			"b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": true,
		},
		Transport: "rpc",
	}
	writeBrokerState(t, brokerStatePath, newerState)

	// Attempting to restore the older checkpoint over newer revocations MUST fail closed.
	if err := RestoreCheckpoint(checkpointDir, journalPath, brokerStatePath); !errors.Is(err, ErrRollbackWouldLoseRevocations) {
		t.Fatalf("expected ErrRollbackWouldLoseRevocations, got %v", err)
	}
}

func TestLoadBrokerStateMatchesProductionHighWaterJSON(t *testing.T) {
	epoch := uuid.New()
	raw := `{"version":1,"epoch":"` + epoch.String() + `","generation":4,"hash":"` + strings.Repeat("a", 64) + `","bindings":{"b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa":"` + strings.Repeat("1", 64) + `"},"retired":{"b-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb":true},"transport":"rpc","policy":"e30="}`
	path := filepath.Join(t.TempDir(), "high-water.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := LoadBrokerState(path)
	if err != nil {
		t.Fatalf("LoadBrokerState rejected valid production high-water.json: %v", err)
	}
	if st.Epoch != epoch || st.Generation != 4 || !st.Retired["b-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"] || string(st.Policy) != "{}" {
		t.Fatalf("unexpected decoded production state: %+v", st)
	}
}

func TestRestoreCheckpointFailsClosedOnMalformedCurrentState(t *testing.T) {
	work := t.TempDir()
	journalPath := filepath.Join(work, "journal.db")
	brokerStatePath := filepath.Join(work, "high-water.json")
	checkpointDir := filepath.Join(work, "checkpoint")
	if err := os.WriteFile(journalPath, []byte("journal-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	epoch := uuid.New()
	writeBrokerState(t, brokerStatePath, BrokerState{
		Version:   policy.Version,
		Revision:  policy.Revision{Epoch: epoch, Generation: 2, Hash: strings.Repeat("a", 64)},
		Bindings:  map[string]string{},
		Retired:   map[string]bool{},
		Transport: "rpc",
	})
	in := PreflightInput{
		DeploymentID: uuid.New(), OriginalMemberID: uuid.New(), AcceptedRevision: strings.Repeat("f", 40),
		OldWriterPaused: true, JournalPath: journalPath, BrokerStatePath: brokerStatePath,
		Target: TargetTopology{ReleaseDigest: "sha256:" + strings.Repeat("c", 64), ReconcilerRole: "ops-reconcile", BrokerRole: "ops-broker", BrokerTCPListen: "10.0.0.10:8443"},
	}
	if _, err := CreateCheckpoint(in, checkpointDir); err != nil {
		t.Fatal(err)
	}
	// Corrupt the live broker state: RestoreCheckpoint MUST fail closed and not overwrite journal or state.
	if err := os.WriteFile(brokerStatePath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journalPath, []byte("journal-newer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreCheckpoint(checkpointDir, journalPath, brokerStatePath); !errors.Is(err, ErrRollbackWouldLoseRevocations) {
		t.Fatalf("expected ErrRollbackWouldLoseRevocations on malformed current state, got %v", err)
	}
	gotJournal, err := os.ReadFile(journalPath)
	if err != nil || string(gotJournal) != "journal-newer" {
		t.Fatal("RestoreCheckpoint overwrote journal despite malformed live broker state")
	}
}

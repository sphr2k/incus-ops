package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/owned"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/management"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

type fakeSnapshotSource struct {
	polls  int
	result gitsource.Result
	err    error
}

func (f *fakeSnapshotSource) Poll(context.Context) (gitsource.Result, error) {
	f.polls++
	return f.result, f.err
}

func (f *fakeSnapshotSource) PollFromAccepted(context.Context, string) (gitsource.Result, error) {
	f.polls++
	return f.result, f.err
}

type recordingModifier struct {
	st        state.State
	published []sourceSpec
}

func (m *recordingModifier) Modify(ctx context.Context, r resource.Resource, fn func(resource.Resource) error, _ ...owned.ModifyOption) error {
	existing, err := m.st.Get(ctx, r.Metadata())
	if err == nil {
		if err := fn(existing); err != nil {
			return err
		}
		if err := m.st.Update(ctx, existing); err != nil {
			return err
		}
		m.published = append(m.published, *existing.(*sourceResource).TypedSpec())
		return nil
	}
	if err := fn(r); err != nil {
		return err
	}
	if err := m.st.Create(ctx, r); err != nil {
		return err
	}
	m.published = append(m.published, *r.(*sourceResource).TypedSpec())
	return nil
}

type fakeManagementCoordinator struct {
	maintainPending bool
	maintainStaged  string
	maintainErr     error
	superseded      []string
	supersedeErr    error
	maintainCalls   int
	scheduleCalls   int
	scheduleErr     error
	onSchedule      func(previousCommit, commit string, previous, desired manifest.Set) error
	settled         bool
}

func (f *fakeManagementCoordinator) Maintain(context.Context) (management.HandoffState, error) {
	f.maintainCalls++
	return management.HandoffState{Pending: f.maintainPending, Staged: f.maintainStaged}, f.maintainErr
}

func (f *fakeManagementCoordinator) Supersede(_ context.Context, commit string) error {
	f.superseded = append(f.superseded, commit)
	if f.supersedeErr == nil {
		f.maintainPending, f.maintainStaged = false, ""
	}
	return f.supersedeErr
}

func (f *fakeManagementCoordinator) Schedule(_ context.Context, previousCommit, commit string, previous, desired manifest.Set) error {
	f.scheduleCalls++
	if f.onSchedule != nil {
		return f.onSchedule(previousCommit, commit, previous, desired)
	}
	return f.scheduleErr
}

func (f *fakeManagementCoordinator) HandoffSettled() bool {
	return f.settled
}

func managementManifestYAML(digest string, extraWorkload bool) string {
	doc := fmt.Sprintf(`apiVersion: incus-ops.io/v1alpha1
kind: Project
metadata:
  name: test
spec:
  incus:
    config:
      features.images: "true"
      features.profiles: "true"
      features.storage.volumes: "true"
---
apiVersion: incus-ops.io/v1alpha1
kind: StoragePool
metadata:
  name: local
spec:
  deletionPolicy: Retain
  incus:
    driver: dir
---
apiVersion: incus-ops.io/v1alpha1
kind: Network
metadata:
  name: mgmt-net
spec:
  type: bridge
  config:
    ipv4.address: 10.200.0.1/24
    ipv4.nat: "false"
    ipv6.address: none
---
apiVersion: incus-ops.io/v1alpha1
kind: ManagementConfiguration
metadata:
  name: incus-ops
  project: test
spec:
  volumes:
    ops-inputs: {directory: management}
  incus:
    clientCertificate: {valueFrom: {volumeRef: {volume: ops-inputs, key: client.crt}}}
    clientKey: {valueFrom: {volumeRef: {volume: ops-inputs, key: client.key}}}
  git:
    token: {valueFrom: {volumeRef: {volume: ops-inputs, key: git-token}}}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata:
  name: broker-files
  project: test
spec:
  type: localFile
  localFile:
    volume: ops-broker-inputs
    directory: secrets
---
apiVersion: incus-ops.io/v1alpha1
kind: IncusOps
metadata:
  name: incus-ops
  project: test
spec:
  reconcilerRef:
    name: reconciler
  brokerRef:
    name: broker
  brokerProviders: [broker-files]
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata:
  name: reconciler
  project: test
spec:
  source:
    oci:
      registry: https://ghcr.io
      repository: example/release
      digest: sha256:%s
  networkRef: {kind: Network, name: mgmt-net}
  storagePool: local
  powerState: Running
  incus:
    type: container
    architecture: x86_64
    config:
      oci.entrypoint: /ko-app/incus-ops reconcile run
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata:
  name: broker
  project: test
spec:
  source:
    oci:
      registry: https://ghcr.io
      repository: example/release
      digest: sha256:%s
  networkRef: {kind: Network, name: mgmt-net}
  storagePool: local
  powerState: Running
  incus:
    type: container
    architecture: x86_64
    config:
      oci.entrypoint: /ko-app/incus-ops broker run
---
apiVersion: incus-ops.io/v1alpha1
kind: StorageVolume
metadata:
  name: data
  project: test
spec:
  pool: local
`, digest, digest)
	if extraWorkload {
		doc += `---
apiVersion: incus-ops.io/v1alpha1
kind: StorageVolume
metadata:
  name: extra
  project: test
spec:
  pool: local
`
	}
	return doc
}

func decodeManagementFixture(t *testing.T, yamlDoc string) (manifest.Set, string) {
	t.Helper()
	set, err := manifest.Decode("test", strings.NewReader(yamlDoc))
	if err != nil {
		t.Fatal(err)
	}
	id, err := set.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return set, id
}

func openTestJournalWithActive(t *testing.T, commit string, set manifest.Set) (*journal.Journal, journal.Revision) {
	t.Helper()
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "journal")
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	store, err := journal.Initialize(ctx, file, binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rev, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, commit, set, nil)
	if err != nil {
		t.Fatal(err)
	}
	return store, rev
}

func setupWorkQueueState(t *testing.T, st state.State, store *journal.Journal, active sourceSpec) *workQueue {
	t.Helper()
	ctx := t.Context()
	volume := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "test", Pool: "local", Name: "data"}
	for _, scope := range []observer.Scope{observation(volume).Scope} {
		cov := observer.NewCoverage(observer.CoverageSpec{Scope: scope, Connected: true, Complete: true})
		if _, err := st.Get(ctx, cov.Metadata()); err != nil {
			if err := st.Create(ctx, cov); err != nil {
				t.Fatal(err)
			}
		}
	}
	res := typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), active)
	if existing, err := st.Get(ctx, res.Metadata()); err == nil {
		*existing.(*sourceResource).TypedSpec() = active
		if err := st.Update(ctx, existing); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := st.Create(ctx, res); err != nil {
			t.Fatal(err)
		}
	}
	return &workQueue{st: st, store: store, apply: true, project: "test"}
}

func assertWritesFenced(t *testing.T, q *workQueue, rev journal.Revision) {
	t.Helper()
	ctx := t.Context()
	volume := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "test", Pool: "local", Name: "data"}
	removed := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "test", Pool: "local", Name: "removed"}
	for _, action := range []func() error{
		func() error { return q.guard(ctx, volume, rev) },
		func() error { return q.retainGuard(ctx, removed, rev) },
		func() error { return q.adoptGuard(ctx, volume, rev) },
	} {
		if err := action(); !errors.Is(err, reconcile.ErrGuard) {
			t.Fatalf("expected ordinary write to be fenced with ErrGuard, got %v", err)
		}
	}
}

func TestSourceRejectsInvalidAndUnauthorizedManagementCandidates(t *testing.T) {
	ctx := t.Context()
	commit1 := strings.Repeat("1", 40)
	commit2 := strings.Repeat("2", 40)
	digest1 := strings.Repeat("a", 64)
	digest2 := strings.Repeat("b", 64)

	baseYAML := managementManifestYAML(digest1, false)
	baseSet, id1 := decodeManagementFixture(t, baseYAML)
	store, rev1 := openTestJournalWithActive(t, commit1, baseSet)
	dir := t.TempDir()

	// Real management.Coordinator with nil Writer: unauthorized management changes
	// must fail in ManagementUpgrade(previous) before any native API call or plan write.
	realCoord := &management.Coordinator{
		Dir:       dir,
		Owner:     uuid.New(),
		Bootstrap: commit1,
		Identity:  id1,
	}
	lifecycle := &managementLifecycle{
		coordinator: realCoord,
		store:       store,
		dir:         dir,
		identity:    id1,
	}

	fakeCoord := &fakeManagementCoordinator{}
	fakeLifecycle := &managementLifecycle{
		coordinator: fakeCoord,
		store:       store,
		dir:         dir,
		identity:    id1,
	}

	st := state.WrapCore(inmem.NewState())
	mod := &recordingModifier{st: st}

	// 1. Invalid YAML, out-of-scope pool, and missing IncusOps must fail in GitSnapshotController
	//    and never invoke managementLifecycle.Schedule.
	invalidCases := map[string]string{
		"invalid-yaml":   "not: [valid: yaml",
		"out-of-scope":   strings.Replace(baseYAML, "pool: local", "pool: foreign-pool", 1),
		"missing-layout": sample,
	}
	for name, doc := range invalidCases {
		t.Run(name, func(t *testing.T) {
			fakeCoord.scheduleCalls = 0
			git := &fakeSnapshotSource{
				result: gitsource.Result{
					Snapshot:        gitsource.SnapshotFromFiles(commit2, "test", [][]byte{[]byte(doc)}),
					FetchedRevision: commit2,
					Fresh:           true,
				},
			}
			sc := &sourceController{
				git:                git,
				store:              store,
				project:            "test",
				pools:              []string{"local"},
				managementIdentity: id1,
				handoff:            fakeLifecycle,
			}
			active, err := sc.restore(ctx)
			if err != nil {
				t.Fatal(err)
			}
			active.Fresh = true
			next := sc.poll(ctx, mod, nil, active, commit1)
			if next.Fresh || next.Reason != "candidate_invalid" || next.Revision != rev1 {
				t.Fatalf("expected invalid candidate rejection, got %+v", next)
			}
			if fakeCoord.scheduleCalls != 0 {
				t.Fatalf("invalid candidate scheduled handoff %d times", fakeCoord.scheduleCalls)
			}
		})
	}

	// 2. Unauthorized management change (e.g., changing architecture alongside digest)
	//    fences ordinary writes, is rejected by managementLifecycle.Schedule, and writes no plan.
	t.Run("unauthorized-management-change", func(t *testing.T) {
		badMgmt := strings.Replace(managementManifestYAML(digest2, false), "architecture: x86_64", "architecture: aarch64", 2)
		git := &fakeSnapshotSource{
			result: gitsource.Result{
				Snapshot:        gitsource.SnapshotFromFiles(commit2, "test", [][]byte{[]byte(badMgmt)}),
				FetchedRevision: commit2,
				Fresh:           true,
			},
		}
		sc := &sourceController{
			git:                git,
			store:              store,
			project:            "test",
			pools:              []string{"local"},
			managementIdentity: id1,
			handoff:            lifecycle,
		}
		active, err := sc.restore(ctx)
		if err != nil {
			t.Fatal(err)
		}
		active.Fresh = true
		mod.published = nil
		next := sc.poll(ctx, mod, nil, active, commit1)
		if next.Fresh || next.Reason != "management_upgrade_blocked" || next.Revision != rev1 {
			t.Fatalf("expected management_upgrade_blocked, got %+v", next)
		}
		if len(mod.published) == 0 || mod.published[0].Fresh || mod.published[0].Reason != "management_upgrade_candidate" {
			t.Fatalf("expected fenced candidate publication before scheduling, got %+v", mod.published)
		}
		if _, err := os.Stat(filepath.Join(dir, "management-upgrade.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unauthorized management change wrote a plan file: %v", err)
		}
		q := setupWorkQueueState(t, st, store, next)
		assertWritesFenced(t, q, rev1)
	})
}

func TestManagementHandoffFencesWritesAndBlocksOverlappingRevisions(t *testing.T) {
	ctx := t.Context()
	commit1 := strings.Repeat("1", 40)
	commit2 := strings.Repeat("2", 40)
	commit3 := strings.Repeat("3", 40)
	digest1 := strings.Repeat("a", 64)
	digest2 := strings.Repeat("b", 64)

	baseSet, id1 := decodeManagementFixture(t, managementManifestYAML(digest1, false))
	store, rev1 := openTestJournalWithActive(t, commit1, baseSet)
	st := state.WrapCore(inmem.NewState())
	mod := &recordingModifier{st: st}
	q := setupWorkQueueState(t, st, store, sourceSpec{Revision: rev1, Fresh: true})

	var scheduledPrev, scheduledNext string
	coord := &fakeManagementCoordinator{}
	coord.onSchedule = func(previousCommit, commit string, _, _ manifest.Set) error {
		// Ordinary writes must already be fenced in state BEFORE Schedule executes.
		assertWritesFenced(t, q, rev1)
		scheduledPrev, scheduledNext = previousCommit, commit
		coord.maintainPending = true
		return nil
	}
	lifecycle := &managementLifecycle{
		coordinator: coord,
		store:       store,
		dir:         t.TempDir(),
		identity:    id1,
	}
	git := &fakeSnapshotSource{
		result: gitsource.Result{
			Snapshot:        gitsource.SnapshotFromFiles(commit2, "test", [][]byte{[]byte(managementManifestYAML(digest2, false))}),
			FetchedRevision: commit2,
			Fresh:           true,
		},
	}
	sc := &sourceController{
		git:                git,
		store:              store,
		project:            "test",
		pools:              []string{"local"},
		managementIdentity: id1,
		handoff:            lifecycle,
	}
	active, err := sc.restore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	active.Fresh = true

	// Poll 1: detects management upgrade candidate, fences writes, delegates to managementLifecycle.Schedule.
	pending := sc.poll(ctx, mod, nil, active, commit1)
	if pending.Fresh || pending.Reason != "management_upgrade_pending" || pending.Revision != rev1 {
		t.Fatalf("expected management_upgrade_pending on active rev1, got %+v", pending)
	}
	if scheduledPrev != commit1 || scheduledNext != commit2 || coord.scheduleCalls != 1 {
		t.Fatalf("unexpected schedule invocation: prev=%s next=%s calls=%d", scheduledPrev, scheduledNext, coord.scheduleCalls)
	}

	// Poll 2: overlapping revision arrives in Git while handoff is pending.
	// Old role must remain fenced and must NOT poll Git or re-schedule.
	pollsBefore := git.polls
	git.result = gitsource.Result{
		Snapshot:        gitsource.SnapshotFromFiles(commit3, "test", [][]byte{[]byte(managementManifestYAML(digest2, true))}),
		FetchedRevision: commit3,
		Fresh:           true,
	}
	stillPending := sc.poll(ctx, mod, nil, pending, commit1)
	if stillPending.Fresh || stillPending.Reason != "management_upgrade_pending" || stillPending.Revision != rev1 {
		t.Fatalf("overlapping revision bypassed pending handoff fence: %+v", stillPending)
	}
	if git.polls != pollsBefore || coord.scheduleCalls != 1 {
		t.Fatalf("pending handoff polled Git (%d -> %d) or re-scheduled (%d)", pollsBefore, git.polls, coord.scheduleCalls)
	}
	q = setupWorkQueueState(t, st, store, stillPending)
	assertWritesFenced(t, q, rev1)
}

func writeTestPlan(t *testing.T, dir string, owner uuid.UUID, bootstrapCommit, prevCommit, commit, fromID, toID, phase string, snapshot []byte) {
	t.Helper()
	payload := map[string]any{
		"Owner":          owner,
		"Bootstrap":      bootstrapCommit,
		"PreviousCommit": prevCommit,
		"Commit":         commit,
		"From":           fromID,
		"To":             toID,
		"FromImage":      strings.Repeat("c", 64),
		"ToImage":        strings.Repeat("d", 64),
		"Architecture":   "x86_64",
		"Reconciler":     "reconciler",
		"Broker":         "broker",
		"ReconcilerSpec": strings.Repeat("e", 64),
		"BrokerSpec":     strings.Repeat("f", 64),
		"Snapshot":       json.RawMessage(snapshot),
		"Phase":          phase,
		"IdentityScheme": manifest.ManagementIdentityScheme,
	}
	if phase == "broker" || phase == "released" || phase == "complete" {
		payload["BrokerStopped"] = time.Now().UTC().Add(-time.Second)
	}
	if phase != "staged" {
		session := uuid.New()
		payload["ControlRevision"] = policy.Revision{
			Epoch:      uuid.New(),
			Generation: 3,
			Hash:       strings.Repeat("9", 64),
		}
		payload["ControlSession"] = session
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "management-upgrade.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestManagementHandoffInterruptionAtEachPersistedPhaseAndResumedReconciliation(t *testing.T) {
	ctx := t.Context()
	owner := uuid.New()
	commit1 := strings.Repeat("1", 40)
	commit2 := strings.Repeat("2", 40)
	commit3 := strings.Repeat("3", 40)
	digest1 := strings.Repeat("a", 64)
	digest2 := strings.Repeat("b", 64)
	wrongID := strings.Repeat("f", 64)

	set1, id1 := decodeManagementFixture(t, managementManifestYAML(digest1, false))
	set2, id2 := decodeManagementFixture(t, managementManifestYAML(digest2, false))
	snap2, err := manifest.EncodeSnapshot(set2)
	if err != nil {
		t.Fatal(err)
	}

	store, rev1 := openTestJournalWithActive(t, commit1, set1)
	dir := t.TempDir()
	st := state.WrapCore(inmem.NewState())
	mod := &recordingModifier{st: st}

	// Verify MayOpenJournal, old-role fencing, and Resume behavior across every persisted phase.
	phaseExpectations := []struct {
		phase        string
		oldMayOpen   bool
		newMayOpen   bool
		newCanResume bool
		newPending   bool
	}{
		{phase: "staged", oldMayOpen: true, newMayOpen: false, newCanResume: false, newPending: true},
		{phase: "fenced", oldMayOpen: false, newMayOpen: false, newCanResume: false, newPending: true},
		{phase: "broker", oldMayOpen: false, newMayOpen: false, newCanResume: false, newPending: true},
		{phase: "released", oldMayOpen: false, newMayOpen: true, newCanResume: true, newPending: true},
		{phase: "complete", oldMayOpen: false, newMayOpen: true, newCanResume: false, newPending: false},
	}

	for _, tc := range phaseExpectations {
		t.Run("phase-"+tc.phase, func(t *testing.T) {
			writeTestPlan(t, dir, owner, commit1, commit1, commit2, id1, id2, tc.phase, snap2)

			if got := management.MayOpenJournal(dir, owner, id1) == nil; got != tc.oldMayOpen {
				t.Fatalf("phase %s: old MayOpenJournal = %v, want %v", tc.phase, got, tc.oldMayOpen)
			}
			if got := management.MayOpenJournal(dir, owner, id2) == nil; got != tc.newMayOpen {
				t.Fatalf("phase %s: successor MayOpenJournal = %v, want %v", tc.phase, got, tc.newMayOpen)
			}
			if management.MayOpenJournal(dir, owner, wrongID) == nil {
				t.Fatalf("phase %s: wrong identity admitted to journal", tc.phase)
			}

			// Old role must stay fenced in every phase (staged..complete) and never poll Git.
			oldCoord := &management.Coordinator{Dir: dir, Owner: owner, Bootstrap: commit1, Identity: id1}
			oldLifecycle := &managementLifecycle{coordinator: oldCoord, store: store, dir: dir, identity: id1}
			oldGit := &fakeSnapshotSource{
				result: gitsource.Result{
					Snapshot:        gitsource.SnapshotFromFiles(commit3, "test", [][]byte{[]byte(managementManifestYAML(digest2, true))}),
					FetchedRevision: commit3,
					Fresh:           true,
				},
			}
			oldSC := &sourceController{
				git:                oldGit,
				store:              store,
				project:            "test",
				pools:              []string{"local"},
				managementIdentity: id1,
				handoff:            oldLifecycle,
			}
			if tc.phase != "staged" {
				// In staged, Maintain calls ensureWorker (needs native Writer); in fenced/broker/released/complete
				// old role Maintain returns (true, nil) purely from the persisted plan.
				oldRes := oldSC.poll(ctx, mod, nil, sourceSpec{Revision: rev1, Fresh: true}, commit1)
				if oldRes.Fresh || oldRes.Reason != "management_upgrade_pending" || oldGit.polls != 0 {
					t.Fatalf("phase %s: old role was not fenced: %+v (polls=%d)", tc.phase, oldRes, oldGit.polls)
				}
			}

			// Wrong successor identity must never activate the plan.
			wrongSC := &sourceController{store: store, project: "test", pools: []string{"local"}, managementIdentity: wrongID}
			wrongLifecycle := &managementLifecycle{store: store, dir: dir, identity: wrongID}
			if err := wrongLifecycle.Resume(ctx, wrongSC); err != nil {
				t.Fatalf("phase %s: wrong identity Resume returned unexpected error: %v", tc.phase, err)
			}
			if !tc.newCanResume && tc.phase != "complete" {
				rev, _, err := store.ActiveSnapshot(ctx)
				if err != nil || rev.Commit != commit1 {
					t.Fatalf("phase %s: journal commit changed prematurely to %q (%v)", tc.phase, rev.Commit, err)
				}
			}

			// Exact successor identity.
			newSC := &sourceController{
				store:              store,
				project:            "test",
				pools:              []string{"local"},
				managementIdentity: id2,
			}
			newLifecycle := &managementLifecycle{store: store, dir: dir, identity: id2}
			if err := newLifecycle.Resume(ctx, newSC); err != nil {
				t.Fatalf("phase %s: exact successor Resume failed: %v", tc.phase, err)
			}

			if tc.newCanResume {
				// Released phase: successor activated EXACT approved commit2 (not commit3) and wrote management-online.
				rev, _, err := store.ActiveSnapshot(ctx)
				if err != nil || rev.Commit != commit2 {
					t.Fatalf("released phase did not activate exact approved commit2: got %q (%v)", rev.Commit, err)
				}
				onlineRaw, err := os.ReadFile(filepath.Join(dir, "management-online"))
				if err != nil || string(onlineRaw) != commit2+"\n" {
					t.Fatalf("released phase did not write management-online for commit2: %q (%v)", string(onlineRaw), err)
				}
				// Interruption before worker marks complete: repeating Resume is idempotent.
				if err := newLifecycle.Resume(ctx, newSC); err != nil {
					t.Fatalf("idempotent Resume after interruption failed: %v", err)
				}
				// While still in released phase, Maintain keeps successor fenced until complete.
				newCoord := &management.Coordinator{Dir: dir, Owner: owner, Bootstrap: commit1, Identity: id2}
				newLifecycle.coordinator = newCoord
				newGit := &fakeSnapshotSource{
					result: gitsource.Result{
						Snapshot:        gitsource.SnapshotFromFiles(commit3, "test", [][]byte{[]byte(managementManifestYAML(digest2, true))}),
						FetchedRevision: commit3,
						Fresh:           true,
					},
				}
				newSC.git = newGit
				newSC.handoff = newLifecycle
				restored, err := newSC.restore(ctx)
				if err != nil {
					t.Fatal(err)
				}
				fenced := newSC.poll(ctx, mod, nil, restored, "")
				if fenced.Fresh || fenced.Reason != "management_upgrade_pending" || newGit.polls != 0 {
					t.Fatalf("successor polled Git before complete phase: %+v (polls=%d)", fenced, newGit.polls)
				}
			}

			if tc.phase == "complete" {
				// Complete phase: Maintain finishes (pending=false), successor resumes normal Git polling,
				// accepts subsequent commit3, and ordinary writes are authorized again.
				newCoord := &fakeManagementCoordinator{maintainPending: false, settled: true}
				newLifecycle.coordinator = newCoord
				newGit := &fakeSnapshotSource{
					result: gitsource.Result{
						Snapshot:        gitsource.SnapshotFromFiles(commit3, "test", [][]byte{[]byte(managementManifestYAML(digest2, true))}),
						FetchedRevision: commit3,
						Fresh:           true,
					},
				}
				newSC.git = newGit
				newSC.handoff = newLifecycle
				restored, err := newSC.restore(ctx)
				if err != nil || restored.Revision.Commit != commit2 || restored.Fresh {
					t.Fatalf("restored successor state unexpected: %+v (%v)", restored, err)
				}
				resumed := newSC.poll(ctx, mod, nil, restored, "")
				if !resumed.Fresh || resumed.Reason != "" || resumed.Revision.Commit != commit3 || len(resumed.graph.nodes) != len(restored.graph.nodes)+1 {
					t.Fatalf("resumed reconciliation did not accept commit3: %+v", resumed)
				}
				q := setupWorkQueueState(t, st, store, resumed)
				volume := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "test", Pool: "local", Name: "data"}
				if !resumed.graph.handedOff || resumed.graph.managementPending() {
					t.Fatal("resumed graph remained management-pending")
				}
				if err := q.guard(ctx, volume, resumed.Revision); errors.Is(err, reconcile.ErrGuard) || errors.Is(err, errManagementUnavailable) {
					t.Fatalf("ordinary write remained fenced after resumed reconciliation: %v", err)
				}
			}
		})
	}
}

func TestSuccessorActivationRejectsMismatchedIdentityOrJournal(t *testing.T) {
	ctx := t.Context()
	owner := uuid.New()
	commit1 := strings.Repeat("1", 40)
	commit2 := strings.Repeat("2", 40)
	divergedCommit := strings.Repeat("9", 40)
	digest1 := strings.Repeat("a", 64)
	digest2 := strings.Repeat("b", 64)

	set1, id1 := decodeManagementFixture(t, managementManifestYAML(digest1, false))
	set2, id2 := decodeManagementFixture(t, managementManifestYAML(digest2, false))
	snap2, err := manifest.EncodeSnapshot(set2)
	if err != nil {
		t.Fatal(err)
	}

	// Journal is at a diverged commit (neither PreviousCommit nor Commit).
	store, _ := openTestJournalWithActive(t, divergedCommit, set1)
	dir := t.TempDir()
	writeTestPlan(t, dir, owner, commit1, commit1, commit2, id1, id2, "released", snap2)

	rt := &Runtime{
		store: store,
		source: &sourceController{
			store:              store,
			project:            "test",
			pools:              []string{"local"},
			managementIdentity: id2,
		},
		management: &managementLifecycle{
			store:    store,
			dir:      dir,
			identity: id2,
		},
	}
	if err := rt.ResumeManagement(ctx); !errors.Is(err, errManagementUnavailable) {
		t.Fatalf("expected errManagementUnavailable on diverged journal, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "management-online")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("diverged journal wrote management-online: %v", err)
	}

	// Matching journal commit, but sourceController has a mismatched managementIdentity.
	store2, _ := openTestJournalWithActive(t, commit1, set1)
	rt2 := &Runtime{
		store: store2,
		source: &sourceController{
			store:              store2,
			project:            "test",
			pools:              []string{"local"},
			managementIdentity: id1, // mismatched with plan.To (id2)
		},
		management: &managementLifecycle{
			store:    store2,
			dir:      dir,
			identity: id2,
		},
	}
	if err := rt2.ResumeManagement(ctx); !errors.Is(err, errManagementUnavailable) {
		t.Fatalf("expected errManagementUnavailable on mismatched source identity, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "management-online")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mismatched source identity wrote management-online: %v", err)
	}
}

// A plan that has not fenced must not lock out a newer revision (#453).
func TestNewerRevisionSupersedesStagedHandoff(t *testing.T) {
	ctx := t.Context()
	commit1, commit2, commit3 := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	digest1, digest2, digest3 := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	baseSet, id1 := decodeManagementFixture(t, managementManifestYAML(digest1, false))
	store, rev1 := openTestJournalWithActive(t, commit1, baseSet)
	mod := &recordingModifier{st: state.WrapCore(inmem.NewState())}
	coord := &fakeManagementCoordinator{maintainPending: true, maintainStaged: commit2}
	var scheduled []string
	coord.onSchedule = func(_, commit string, _, _ manifest.Set) error {
		scheduled = append(scheduled, commit)
		return nil
	}
	git := &fakeSnapshotSource{result: gitsource.Result{
		Snapshot:        gitsource.SnapshotFromFiles(commit2, "test", [][]byte{[]byte(managementManifestYAML(digest2, false))}),
		FetchedRevision: commit2, Fresh: true,
	}}
	sc := &sourceController{git: git, store: store, project: "test", pools: []string{"local"}, managementIdentity: id1,
		handoff: &managementLifecycle{coordinator: coord, store: store, dir: t.TempDir(), identity: id1}}
	active, err := sc.restore(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// The staged revision is still the newest one: keep waiting.
	waiting := sc.poll(ctx, mod, nil, active, commit1)
	if waiting.Fresh || waiting.Reason != "management_upgrade_pending" || len(coord.superseded) != 0 || len(scheduled) != 0 {
		t.Fatalf("staged revision re-planned: %+v superseded=%v scheduled=%v", waiting, coord.superseded, scheduled)
	}
	// Git polls follow the normal interval while staged.
	sc.interval = time.Hour
	polls := git.polls
	sc.poll(ctx, mod, nil, waiting, commit1)
	if git.polls != polls {
		t.Fatal("staged handoff polled Git faster than the source interval")
	}
	sc.interval, sc.stagedPoll = 0, time.Time{}

	// An invalid revision keeps the staged plan.
	git.result = gitsource.Result{
		Snapshot:        gitsource.SnapshotFromFiles(commit3, "test", [][]byte{[]byte("kind: Broken\n")}),
		FetchedRevision: commit3, Fresh: true,
	}
	if kept := sc.poll(ctx, mod, nil, waiting, commit1); len(coord.superseded) != 0 || kept.Reason != "management_upgrade_pending" {
		t.Fatalf("invalid revision superseded the staged plan: %+v %v", kept, coord.superseded)
	}
	sc.stagedPoll = time.Time{}

	// A fix release lands. It replaces the staged plan before it is staged.
	git.result = gitsource.Result{
		Snapshot:        gitsource.SnapshotFromFiles(commit3, "test", [][]byte{[]byte(managementManifestYAML(digest3, false))}),
		FetchedRevision: commit3, Fresh: true,
	}
	next := sc.poll(ctx, mod, nil, waiting, commit1)
	if !slices.Equal(coord.superseded, []string{commit3}) || !slices.Equal(scheduled, []string{commit3}) ||
		next.Reason != "management_upgrade_pending" || next.Revision != rev1 {
		t.Fatalf("fix release did not replace the staged plan: %+v superseded=%v scheduled=%v", next, coord.superseded, scheduled)
	}

	// A revert to the active identity activates without a handoff.
	coord.maintainPending, coord.maintainStaged, coord.superseded, scheduled = true, commit3, nil, nil
	revert := strings.Repeat("4", 40)
	git.result = gitsource.Result{
		Snapshot:        gitsource.SnapshotFromFiles(revert, "test", [][]byte{[]byte(managementManifestYAML(digest1, true))}),
		FetchedRevision: revert, Fresh: true,
	}
	reverted := sc.poll(ctx, mod, nil, next, commit1)
	if !slices.Equal(coord.superseded, []string{revert}) || len(scheduled) != 0 || !reverted.Fresh || reverted.Revision.Commit != revert {
		t.Fatalf("revert was not admitted after superseding: %+v superseded=%v scheduled=%v", reverted, coord.superseded, scheduled)
	}
}

// A binding plan keeps the old reconciler fenced when superseding fails.
func TestFailedSupersedeKeepsStagedHandoffPending(t *testing.T) {
	ctx := t.Context()
	commit1, commit2, commit3 := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	baseSet, id1 := decodeManagementFixture(t, managementManifestYAML(strings.Repeat("a", 64), false))
	store, rev1 := openTestJournalWithActive(t, commit1, baseSet)
	coord := &fakeManagementCoordinator{maintainPending: true, maintainStaged: commit2, supersedeErr: errManagementUnavailable}
	git := &fakeSnapshotSource{result: gitsource.Result{
		Snapshot:        gitsource.SnapshotFromFiles(commit3, "test", [][]byte{[]byte(managementManifestYAML(strings.Repeat("a", 64), true))}),
		FetchedRevision: commit3, Fresh: true,
	}}
	sc := &sourceController{git: git, store: store, project: "test", pools: []string{"local"}, managementIdentity: id1,
		handoff: &managementLifecycle{coordinator: coord, store: store, dir: t.TempDir(), identity: id1}}
	active, err := sc.restore(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := sc.poll(ctx, &recordingModifier{st: state.WrapCore(inmem.NewState())}, nil, active, commit1)
	if got.Fresh || got.Reason != "management_upgrade_pending" || got.Revision != rev1 || coord.scheduleCalls != 0 {
		t.Fatalf("revision admitted although the plan stayed: %+v", got)
	}
}

// The first successor after a handoff staged by a release before identity
// scheme 2 activated a snapshot without authored input. It must accept the
// same Git revision, which now carries that input.
func TestSuccessorReadmitsRevisionStagedWithPreviousScheme(t *testing.T) {
	ctx := t.Context()
	commit := strings.Repeat("2", 40)
	doc := managementManifestYAML(strings.Repeat("a", 64), true)
	set, _ := decodeManagementFixture(t, doc)
	data, err := manifest.EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatal(err)
	}
	delete(env, "managementInput")
	legacyData, _ := json.Marshal(env)
	legacy, err := manifest.DecodeSnapshot(legacyData)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := legacy.ManagementIdentityOf(manifest.PreviousManagementIdentityScheme)
	if err != nil {
		t.Fatal(err)
	}
	store, rev := openTestJournalWithActive(t, commit, legacy)
	git := &fakeSnapshotSource{result: gitsource.Result{
		Snapshot:        gitsource.SnapshotFromFiles(commit, "test", [][]byte{[]byte(doc)}),
		FetchedRevision: commit, Fresh: true,
	}}
	coord := &fakeManagementCoordinator{}
	sc := &sourceController{git: git, store: store, project: "test", pools: []string{"local"}, managementIdentity: identity,
		handoff: &managementLifecycle{coordinator: coord, store: store, dir: t.TempDir(), identity: identity}}
	active, err := sc.restore(ctx)
	if err != nil || active.graph == nil {
		t.Fatalf("restore: %+v, %v", active, err)
	}
	got := sc.poll(ctx, &recordingModifier{st: state.WrapCore(inmem.NewState())}, nil, active, "")
	if !got.Fresh || got.Reason != "" || got.Revision != rev || coord.scheduleCalls != 0 {
		t.Fatalf("successor did not readmit its revision: %+v (schedules %d)", got, coord.scheduleCalls)
	}
	_, stored, err := store.ActiveSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	upgraded, err := manifest.DecodeSnapshot(stored)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := upgraded.ManagementIdentity(); err != nil {
		t.Fatalf("the journal snapshot did not gain the authored input: %v", err)
	}
}

// legacyManagementManifestYAML is managementManifestYAML in the credential
// form that ADR-040 removed, as a release before it staged and activated it.
func legacyManagementManifestYAML(t *testing.T, digest string) string {
	t.Helper()
	doc := managementManifestYAML(digest, true)
	const managed = `kind: ManagementConfiguration
metadata:
  name: incus-ops
  project: test
spec:
  volumes:
    ops-inputs: {directory: management}
  incus:
    clientCertificate: {valueFrom: {volumeRef: {volume: ops-inputs, key: client.crt}}}
    clientKey: {valueFrom: {volumeRef: {volume: ops-inputs, key: client.key}}}
  git:
    token: {valueFrom: {volumeRef: {volume: ops-inputs, key: git-token}}}
`
	if !strings.Contains(doc, managed) || !strings.Contains(doc, "  brokerProviders: [broker-files]\n") {
		t.Fatal("fixture credentials changed")
	}
	doc = strings.Replace(doc, managed, `kind: SecretProvider
metadata:
  name: local-files
  project: test
spec:
  type: localFile
  localFile:
    volume: ops-inputs
    directory: management
`, 1)
	return strings.Replace(doc, "  brokerProviders: [broker-files]\n", `  brokerProviders: [broker-files]
  credentials:
    incusClientCertificate: {provider: local-files, key: client.crt}
    incusClientKey: {provider: local-files, key: client.key}
    gitToken: {provider: local-files, key: git-token}
`, 1)
}

// A release with ADR-040 that took over a revision in the removed credential
// form keeps that revision active: reading the same commit from Git rejects
// it without staging a handoff. The migrated revision on the same image is a
// management handoff.
func TestSuccessorKeepsRemovedFormRevisionUntilGitMigrates(t *testing.T) {
	ctx := t.Context()
	commit, migrated := strings.Repeat("2", 40), strings.Repeat("3", 40)
	digest := strings.Repeat("a", 64)
	legacyDoc := legacyManagementManifestYAML(t, digest)
	if _, err := manifest.Decode("test", strings.NewReader(legacyDoc)); err == nil {
		t.Fatal("Git admission accepted the removed credential form")
	}
	legacy, err := manifest.DecodeRemovedCredentialForm("test", strings.NewReader(legacyDoc))
	if err != nil {
		t.Fatal(err)
	}
	identity, err := legacy.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	store, rev := openTestJournalWithActive(t, commit, legacy)
	git := &fakeSnapshotSource{result: gitsource.Result{
		Snapshot:        gitsource.SnapshotFromFiles(commit, "test", [][]byte{[]byte(legacyDoc)}),
		FetchedRevision: commit, Fresh: true,
	}}
	coord := &fakeManagementCoordinator{}
	sc := &sourceController{git: git, store: store, project: "test", pools: []string{"local"}, managementIdentity: identity,
		handoff: &managementLifecycle{coordinator: coord, store: store, dir: t.TempDir(), identity: identity}}
	active, err := sc.restore(ctx)
	if err != nil || active.graph == nil {
		t.Fatalf("restore of the removed-form journal snapshot: %+v, %v", active, err)
	}
	modifier := &recordingModifier{st: state.WrapCore(inmem.NewState())}
	got := sc.poll(ctx, modifier, nil, active, "")
	if got.Revision != rev || got.Reason != "candidate_invalid" || coord.scheduleCalls != 0 {
		t.Fatalf("the unchanged removed-form revision: %+v (schedules %d)", got, coord.scheduleCalls)
	}

	migratedDoc := managementManifestYAML(digest, true)
	git.result = gitsource.Result{
		Snapshot:        gitsource.SnapshotFromFiles(migrated, "test", [][]byte{[]byte(migratedDoc)}),
		FetchedRevision: migrated, Fresh: true,
	}
	var transition manifest.ManagementTransition
	coord.onSchedule = func(_, next string, previous, desired manifest.Set) error {
		if next != migrated {
			t.Fatalf("staged %s, want %s", next, migrated)
		}
		transition, err = desired.ManagementTransition(previous)
		return err
	}
	got = sc.poll(ctx, modifier, nil, got, "")
	if coord.scheduleCalls != 1 || got.Reason != "management_upgrade_pending" {
		t.Fatalf("the migrated revision did not stage a handoff: %+v (schedules %d)", got, coord.scheduleCalls)
	}
	if !transition.CredentialsMigrated || transition.ImageChanged {
		t.Fatalf("unexpected transition %+v", transition)
	}
}

package management

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/bootstrap"
	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// stagedFixture writes a staged settings plan with its running helper.
func stagedFixture(t *testing.T) (Plan, *fakeNative, string, Coordinator) {
	t.Helper()
	p, n := settingsFixture(t)
	n.instances[workerName] = &api.Instance{Name: workerName, Type: "container", StatusCode: api.Running,
		InstancePut: api.InstancePut{Architecture: p.Architecture, Config: api.ConfigMap{
			incusapi.BootstrapOwnerKey: p.Owner.String(), workerKey: p.Commit, "volatile.base_image": p.ToImage}}}
	dir := t.TempDir()
	root := openTestRoot(t, dir)
	if err := policy.WriteFile(root, bootstrap.HandoffFile, marker(p, p.From), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writePlan(root, p); err != nil {
		t.Fatal(err)
	}
	return p, n, dir, Coordinator{Writer: n, Dir: dir, Owner: p.Owner, Bootstrap: p.Bootstrap, Identity: p.From}
}

func (n *fakeNative) RemoveManagementWorker(_ context.Context, name string, owner uuid.UUID, commit string) (uuid.UUID, error) {
	live := n.instances[name]
	if live == nil || live.Config[incusapi.BootstrapOwnerKey] != owner.String() || live.Config[workerKey] != commit {
		return uuid.Nil, api.StatusErrorf(http.StatusNotFound, "not found")
	}
	delete(n.instances, name)
	return uuid.New(), nil
}

func readTestPlan(t *testing.T, dir string) Plan {
	t.Helper()
	p, err := ReadPlan(openTestRoot(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWorkerAbortsStagedPlanItCannotReproduce(t *testing.T) {
	p, n, dir, c := stagedFixture(t)
	p.To = strings.Repeat("e", 64)
	if err := writePlan(openTestRoot(t, dir), p); err != nil {
		t.Fatal(err)
	}
	w := upgradeWorker{Coordinator: c, root: openTestRoot(t, dir)}
	run, err := w.admit(t.Context(), p, io.Discard)
	if run || err != nil {
		t.Fatalf("admit = %v, %v; want an idle helper without error", run, err)
	}
	aborted := readTestPlan(t, dir)
	if aborted.Phase != "aborted" || !strings.Contains(aborted.Reason, "the plan expects "+p.To) {
		t.Fatalf("plan = %s %q, want aborted with the identity mismatch", aborted.Phase, aborted.Reason)
	}
	// The old roles were never touched and keep their journal.
	if MayOpenJournal(dir, p.Owner, p.From) != nil || MayOpenJournal(dir, p.Owner, p.To) == nil {
		t.Fatal("aborted plan changed journal ownership")
	}
	for _, r := range p.roles() {
		if n.instances[r.name].StatusCode != api.Running {
			t.Fatalf("role %s stopped before fencing", r.name)
		}
	}
	// The old reconciler retires the idle helper and resumes Git admission.
	state, err := c.Maintain(t.Context())
	if err != nil || state.Pending || n.instances[workerName] != nil {
		t.Fatalf("maintain = %+v, %v (helper present %v)", state, err, n.instances[workerName] != nil)
	}
	if !c.HandoffSettled() {
		t.Fatal("aborted plan left the active roles unsettled")
	}
}

func TestWorkerFailsFencedPlanItCannotReproduce(t *testing.T) {
	p, _, dir, c := stagedFixture(t)
	p.To, p.Phase = strings.Repeat("e", 64), fenced
	if err := writePlan(openTestRoot(t, dir), p); err != nil {
		t.Fatal(err)
	}
	w := upgradeWorker{Coordinator: c, root: openTestRoot(t, dir)}
	if run, err := w.admit(t.Context(), p, io.Discard); run || err == nil {
		t.Fatal("fenced plan was admitted or silently aborted")
	}
	if readTestPlan(t, dir).Phase != fenced {
		t.Fatal("a binding plan was aborted")
	}
}

func TestNewRevisionSupersedesStagedPlan(t *testing.T) {
	p, n, dir, c := stagedFixture(t)
	next := strings.Repeat("d", 40)
	if err := c.Supersede(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	superseded := readTestPlan(t, dir)
	if superseded.Phase != aborted || superseded.Reason != supersededReason+next || n.instances[workerName] != nil {
		t.Fatalf("plan = %s %q (helper present %v)", superseded.Phase, superseded.Reason, n.instances[workerName] != nil)
	}
	// A helper that missed its removal must not fence the superseded plan.
	epoch := uuid.New()
	current := policy.Revision{Epoch: epoch, Generation: 3, Hash: strings.Repeat("a", 64)}
	control := &fakeControlStatus{status: &pb.BrokerStatus{Session: uuid.NewString(), Accepted: brokercontrol.Revision(current),
		Active: brokercontrol.Revision(current), Ready: true, ObservedAtUnixNano: time.Now().UnixNano()}}
	w := upgradeWorker{Coordinator: c, root: openTestRoot(t, dir), rpc: control, epoch: epoch}
	if _, err := w.step(t.Context(), p); err == nil || readTestPlan(t, dir).Phase != aborted {
		t.Fatal("helper fenced a superseded plan")
	}
	if state, err := c.Maintain(t.Context()); err != nil || state.Pending {
		t.Fatalf("maintain after supersede = %+v, %v", state, err)
	}
}

func TestBindingPlanCannotBeSuperseded(t *testing.T) {
	p, n, dir, c := stagedFixture(t)
	p.Phase = fenced
	if err := writePlan(openTestRoot(t, dir), p); err != nil {
		t.Fatal(err)
	}
	if err := c.Supersede(t.Context(), strings.Repeat("d", 40)); err == nil {
		t.Fatal("fenced plan was superseded")
	}
	if readTestPlan(t, dir).Phase != fenced || n.instances[workerName] == nil {
		t.Fatal("fenced plan or its helper changed")
	}
	if state, err := c.Maintain(t.Context()); err != nil || !state.Pending || state.Staged != "" {
		t.Fatalf("fenced plan state = %+v, %v; want binding", state, err)
	}
}

func TestSupersedeWaitsForTheFencingLease(t *testing.T) {
	_, n, dir, c := stagedFixture(t)
	lease, err := policy.LockFile(openTestRoot(t, dir), transitionLock)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Supersede(t.Context(), strings.Repeat("d", 40)); err == nil {
		t.Fatal("supersede raced the helper's fencing lease")
	}
	_ = lease.Close()
	if readTestPlan(t, dir).Phase != staged || n.instances[workerName] == nil {
		t.Fatal("plan changed while the helper held the lease")
	}
}

func TestPlanAcceptsCurrentAndPreviousIdentityScheme(t *testing.T) {
	p, _ := settingsFixture(t)
	set, err := manifest.DecodeSnapshot(p.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := set.ManagementIdentityOf(manifest.PreviousManagementIdentityScheme)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Desired(); err != nil {
		t.Fatalf("current scheme: %v", err)
	}
	// A plan of a release before scheme 2 omits the scheme.
	old := p
	old.To, old.IdentityScheme = legacy, 0
	if !old.valid() {
		t.Fatal("legacy plan rejected")
	}
	if _, err := old.Desired(); err != nil {
		t.Fatalf("previous scheme: %v", err)
	}
	old.IdentityScheme = manifest.ManagementIdentityScheme
	if _, err := old.Desired(); err == nil {
		t.Fatal("identity of one scheme accepted under the other")
	}
	unknown := p
	unknown.IdentityScheme = manifest.ManagementIdentityScheme + 1
	if unknown.valid() {
		t.Fatal("unknown identity scheme admitted")
	}
	noReason := p
	noReason.Phase = aborted
	if noReason.valid() {
		t.Fatal("aborted plan without reason admitted")
	}
	stray := p
	stray.Reason = "stray"
	if stray.valid() {
		t.Fatal("reason on an active plan admitted")
	}
}

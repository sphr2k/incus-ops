package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/managementplan"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// planFake is a read-only Incus view for the bootstrap review. It records
// every call so a test can prove that the review only reads.
type planFake struct {
	project   string
	instances map[string]*api.Instance
	calls     []string
}

func (f *planFake) Project() string { return f.project }

func (f *planFake) GetInstance(_ context.Context, name string) (*api.Instance, string, error) {
	f.calls = append(f.calls, "GetInstance "+name)
	live, ok := f.instances[name]
	if !ok {
		return nil, "", api.StatusErrorf(http.StatusNotFound, "not found")
	}
	clone := *live
	clone.Config = maps.Clone(live.Config)
	return &clone, "etag-" + name, nil
}

func (f *planFake) OCIImageProcess(_ context.Context, fingerprint string) (incusapi.OCIProcess, error) {
	f.calls = append(f.calls, "OCIImageProcess "+fingerprint)
	var process incusapi.OCIProcess
	process.User.UID, process.User.GID = 1000, 1000
	return process, nil
}

func (f *planFake) observed(call string) incusapi.BootstrapObservation {
	f.calls = append(f.calls, call)
	return incusapi.BootstrapObservation{Action: "unchanged", Live: call}
}

func (f *planFake) ObserveBootstrapProject(_ context.Context, name string, _ uuid.UUID, _ api.ProjectPut, _ bool) incusapi.BootstrapObservation {
	return f.observed("ObserveBootstrapProject " + name)
}

func (f *planFake) ObserveBootstrapPool(_ context.Context, name, _ string, _ uuid.UUID, _ bool, _ []string, _ bool) incusapi.BootstrapObservation {
	return f.observed("ObserveBootstrapPool " + name)
}

func (f *planFake) ObserveBootstrapNetwork(_ context.Context, network manifest.Network, _ uuid.UUID, _, _ bool) incusapi.BootstrapObservation {
	return f.observed("ObserveBootstrapNetwork " + network.Metadata.Name)
}

func (f *planFake) ObserveBootstrapFallbackNetwork(_ context.Context, name string, _ bool) incusapi.BootstrapObservation {
	return f.observed("ObserveBootstrapFallbackNetwork " + name)
}

func (f *planFake) ObserveBootstrapVolume(_ context.Context, _, name string, _ uuid.UUID, _ string, _ bool) incusapi.BootstrapObservation {
	return f.observed("ObserveBootstrapVolume " + name)
}

const planFingerprint = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// reviewFixture is a bootstrap deployment of the monitoring example and the
// live roles that this bootstrap would have created.
type reviewFixture struct {
	d     deployment
	cfg   Options
	set   manifest.Set
	plan  manifest.BootstrapPlan
	reads *planFake
}

func newReviewFixture(t *testing.T, clustered bool) reviewFixture {
	t.Helper()
	set := monitoringSnapshot(t)
	plan, err := set.PlanBootstrap(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []manifest.Instance{plan.Reconciler, plan.Broker} {
		role.Spec.Source.OCI.Digest = "sha256:" + strings.Repeat("a", 64)
	}
	cfg := Options{Revision: strings.Repeat("c", 40), Endpoint: "https://incus.invalid:8443",
		ClientCert: testInput(t, "synthetic-pem-data"), ClientKey: testInput(t, "synthetic-private-key-data"),
		BrokerTokens: map[string]string{"doppler": testInput(t, "synthetic-token")}, ClusterMember: "xps"}
	cfg.Git.TokenFile = testInput(t, "synthetic-git-read-marker")
	standalone, err := makeLayout(set, plan, cfg)
	if err != nil {
		t.Fatal(err)
	}
	state := checkpoint{Owner: uuid.New(), Epoch: uuid.New(), Authorized: true}
	render := func(set manifest.Set, l layout) [2]api.InstancesPost {
		identity, err := set.ManagementIdentity()
		if err != nil {
			t.Fatal(err)
		}
		d := deployment{layout: l, state: state, identity: identity}
		for i := range d.layout.roles {
			d.layout.roles[i].Config["oci.uid"], d.layout.roles[i].Config["oci.gid"] = "1000", "1000"
		}
		d.commands(cfg, set, planFingerprint)
		return d.layout.roles
	}
	reads := &planFake{project: set.Project.Metadata.Name, instances: make(map[string]*api.Instance)}
	// The live roles are those of a standalone bootstrap on member xps.
	for _, role := range render(set, standalone) {
		config := maps.Clone(role.Config)
		config["volatile.base_image"] = planFingerprint
		reads.instances[role.Name] = &api.Instance{Name: role.Name, Project: reads.project, Type: string(role.Type),
			StatusCode: api.Running, InstancePut: api.InstancePut{Architecture: role.Architecture,
				Profiles: slices.Clone(role.Profiles), Devices: role.Devices, Config: config}}
	}
	desired := set
	if clustered {
		incusOps := *set.IncusOps
		incusOps.Spec.Cluster = &manifest.ClusterSpec{StandaloneMember: "xps", Members: []manifest.ClusterMemberSpec{
			{Name: "xps", Pools: []string{standalone.pool}},
			{Name: "oci", Pools: []string{"local"}, Broker: &manifest.ClusterBrokerSpec{Address: "10.20.0.12:7443"}},
		}}
		desired.IncusOps = &incusOps
	}
	l, err := makeLayout(desired, plan, cfg)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := desired.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return reviewFixture{d: deployment{layout: l, state: state, identity: identity}, cfg: cfg, set: desired, plan: plan, reads: reads}
}

func (f reviewFixture) review(t *testing.T) LivePlan {
	t.Helper()
	return f.d.livePlan(t.Context(), f.reads, f.cfg, f.set, f.plan, []byte("synthetic-pin"))
}

func roleChange(t *testing.T, review LivePlan, name string) PlannedChange {
	t.Helper()
	for _, change := range review.Resources {
		if change.Kind == "Instance" && change.Name == name {
			return change
		}
	}
	t.Fatalf("plan has no role %s: %+v", name, review.Resources)
	return PlannedChange{}
}

func fieldNames(change PlannedChange) []string {
	var names []string
	for _, field := range change.Fields {
		names = append(names, field.Field)
	}
	return names
}

func TestBootstrapReviewOfMatchingRolesIsANoOp(t *testing.T) {
	f := newReviewFixture(t, false)
	review := f.review(t)
	for _, change := range review.Resources {
		if change.Action != "unchanged" {
			t.Fatalf("a matching deployment plans %s %s %s: %s %v", change.Action, change.Kind, change.Name, change.Blocker, change.Fields)
		}
	}
	if review.Blocked() || approve(review, review.Digest) != nil {
		t.Fatal("a no-op review is not approvable")
	}
	// Preview performs no native write: the review gets the read-only view,
	// and every call it made on that view is a read.
	for _, call := range f.reads.calls {
		if !strings.HasPrefix(call, "Get") && !strings.HasPrefix(call, "Observe") && !strings.HasPrefix(call, "OCIImageProcess") {
			t.Fatalf("the review made a non-read call: %s", call)
		}
	}
	reader := reflect.TypeFor[planReader]()
	for i := range reader.NumMethod() {
		name := reader.Method(i).Name
		if name != "Project" && name != "OCIImageProcess" && !strings.HasPrefix(name, "Get") && !strings.HasPrefix(name, "Observe") {
			t.Fatalf("the read-only review view exposes %s", name)
		}
	}
}

func TestBootstrapReviewPlansRepairableFieldChanges(t *testing.T) {
	f := newReviewFixture(t, false)
	reconciler := f.d.layout.roles[0].Name
	live := f.reads.instances[reconciler]
	live.StatusCode = api.Stopped
	live.Config["limits.memory"] = "1536MiB"
	change := roleChange(t, f.review(t), reconciler)
	if change.Action != "update" || change.Blocker != "" {
		t.Fatalf("a stopped role with drifted limits plans %s: %s", change.Action, change.Blocker)
	}
	if got := fieldNames(change); !slices.Equal(got[:2], []string{"power", "limits.memory"}) {
		t.Fatalf("unexpected field changes: %v", got)
	}
}

func TestBootstrapReviewNamesTheClusterSwitchAsAHandoffChange(t *testing.T) {
	f := newReviewFixture(t, true)
	reconciler, broker := f.d.layout.roles[0].Name, f.d.layout.roles[1].Name
	review := f.review(t)
	change := roleChange(t, review, reconciler)
	fields := fieldNames(change)
	if change.Action != "blocked" || !strings.Contains(change.Blocker, "management handoff") {
		t.Fatalf("the pending cluster switch plans %s: %s", change.Action, change.Blocker)
	}
	// The cluster declaration leaves the management identity unchanged, so
	// the switch is the only difference, and it is recognized as one.
	if want := []string{"entrypoint." + managementplan.ClusterMemberFlag, "entrypoint." + managementplan.ClusterConfigFlag}; !slices.Equal(fields, want) {
		t.Fatalf("the cluster switch is not named as %v: %v", want, fields)
	}
	if got := roleChange(t, review, broker); got.Action != "unchanged" {
		t.Fatalf("the broker takes no cluster flag but plans %s: %+v", got.Action, got)
	}

	// Once the handoff has switched the reconciler, the review is clean.
	switched := newReviewFixture(t, true)
	for i, role := range switched.d.layout.roles {
		d := switched.d
		for j := range d.layout.roles {
			d.layout.roles[j].Config = maps.Clone(d.layout.roles[j].Config)
			d.layout.roles[j].Devices = maps.Clone(d.layout.roles[j].Devices)
			d.layout.roles[j].Config["oci.uid"], d.layout.roles[j].Config["oci.gid"] = "1000", "1000"
		}
		d.commands(switched.cfg, switched.set, planFingerprint)
		live := switched.reads.instances[role.Name]
		live.Devices = d.layout.roles[i].Devices
		maps.Copy(live.Config, d.layout.roles[i].Config)
	}
	if change := roleChange(t, switched.review(t), reconciler); change.Action != "unchanged" {
		t.Fatalf("a switched reconciler plans %s: %s %v", change.Action, change.Blocker, change.Fields)
	}
}

func TestBootstrapReviewBlocksAFixedFieldChange(t *testing.T) {
	f := newReviewFixture(t, false)
	broker := f.d.layout.roles[1].Name
	live := f.reads.instances[broker]
	live.Config["environment.TOKEN"] = "synthetic-secret-value"
	f.d.layout.roles[1].Config["environment.TOKEN"] = "other-synthetic-secret"
	review := f.review(t)
	change := roleChange(t, review, broker)
	if change.Action != "blocked" || !slices.Contains(fieldNames(change), "config.environment.TOKEN") {
		t.Fatalf("a changed bootstrap input plans %s: %v", change.Action, change.Fields)
	}
	raw, err := json.Marshal(review)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "synthetic-secret-value") || strings.Contains(string(raw), "other-synthetic-secret") {
		t.Fatal("the plan prints a configuration value that may be secret")
	}
	if approve(review, review.Digest) == nil {
		t.Fatal("a blocked review was approved")
	}
}

func TestBootstrapReviewOfAMissingRole(t *testing.T) {
	f := newReviewFixture(t, false)
	reconciler := f.d.layout.roles[0].Name
	delete(f.reads.instances, reconciler)
	// After the handoff, bootstrap does not recreate a role next to the
	// running reconciler: the recovery is named, not executed.
	change := roleChange(t, f.review(t), reconciler)
	if change.Action != "blocked" || !strings.Contains(change.Blocker, "management-recovery") {
		t.Fatalf("a missing handed-off role plans %s: %s", change.Action, change.Blocker)
	}
	f.d.state.Authorized = false
	if change := roleChange(t, f.review(t), reconciler); change.Action != "create" {
		t.Fatalf("a missing role before the handoff plans %s", change.Action)
	}
}

func TestBootstrapReviewFreshness(t *testing.T) {
	f := newReviewFixture(t, false)
	reviewed := f.review(t)
	if err := approve(f.review(t), reviewed.Digest); err != nil {
		t.Fatalf("an unchanged deployment made the review stale: %v", err)
	}
	f.reads.instances[f.d.layout.roles[1].Name].StatusCode = api.Stopped
	if err := approve(f.review(t), reviewed.Digest); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("a changed role kept the review fresh: %v", err)
	}
	if err := approve(LivePlan{}, ""); err == nil {
		t.Fatal("a plan without a digest was approved")
	}
}

func TestBootstrapReviewIsSecretSafe(t *testing.T) {
	f := newReviewFixture(t, false)
	raw, err := json.Marshal(f.review(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, files := range f.d.layout.files {
		for _, file := range files {
			if strings.Contains(string(raw), string(file.data)) {
				t.Fatal("the bootstrap plan contains credential material")
			}
		}
	}
}

func TestPlanReservationPreservesAnAppliedCheckpoint(t *testing.T) {
	store := &memoryCheckpoints{}
	applied := checkpoint{Owner: uuid.New(), Epoch: uuid.New(), Binding: "binding", Revision: "r", Broker: "b", Reconciler: "r", Authorized: true}
	if err := saveStoredCheckpoint(t.Context(), store, applied); err != nil {
		t.Fatal(err)
	}
	before := slices.Clone(store.raw)
	// A preview over an applied checkpoint reuses it and writes nothing.
	state, err := reservePlan(t.Context(), store, checkpointExpectation{state: checkpoint{Binding: "binding", Revision: "r", Broker: "b", Reconciler: "r"}})
	if err != nil || state.Owner != applied.Owner || state.Epoch != applied.Epoch || !state.Authorized || state.PlanOnly {
		t.Fatalf("the preview changed the applied checkpoint: %+v %v", state, err)
	}
	if !slices.Equal(store.raw, before) {
		t.Fatal("the preview rewrote the applied checkpoint")
	}
	// A renamed role is named, and the checkpoint is kept.
	_, err = reservePlan(t.Context(), store, checkpointExpectation{state: checkpoint{Binding: "binding", Revision: "r", Broker: "b2", Reconciler: "r"}})
	var rename *managementplan.RenameError
	if !errors.As(err, &rename) || rename.Reason() != managementplan.ReasonRoleRemoved || !strings.Contains(err.Error(), "renamed from b to b2") {
		t.Fatalf("a renamed broker was not named: %v", err)
	}
	if !slices.Equal(store.raw, before) {
		t.Fatal("a rejected preview rewrote the checkpoint")
	}
	// A fresh target receives an explicit PlanOnly reservation.
	empty := &memoryCheckpoints{}
	reserved, err := reservePlan(t.Context(), empty, checkpointExpectation{state: checkpoint{Binding: "binding"}})
	if err != nil || !reserved.PlanOnly || reserved.Authorized || reserved.Owner == uuid.Nil {
		t.Fatalf("no plan reservation: %+v %v", reserved, err)
	}
}

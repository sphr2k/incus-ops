package engine

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/gitsource"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func memberFixture() []manifest.MemberEnrollment {
	return []manifest.MemberEnrollment{
		{Name: "node-a", ID: uuid.MustParse("00000000-0000-4000-8000-00000000000a")},
		{Name: "node-b", ID: uuid.MustParse("00000000-0000-4000-8000-00000000000b")},
	}
}

// instanceDoc renders a placed container; extra is appended to its spec.
func instanceDoc(name, member, extra string, mounts ...string) string {
	var devices []string
	for _, volume := range mounts {
		devices = append(devices, fmt.Sprintf("%s: {type: disk, pool: local, source: %s, path: /%s}", volume, volume, volume))
	}
	return fmt.Sprintf(`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: %s}, spec: {placement: {member: %s}, incus: {type: container, devices: {%s}}%s}}`,
		name, member, strings.Join(devices, ", "), extra)
}

func volumeDoc(name, member string) string {
	return fmt.Sprintf(`{apiVersion: "incus-ops.io/v1alpha1", kind: StorageVolume, metadata: {name: %s}, spec: {pool: local, placement: {member: %s}}}`, name, member)
}

// clusterSet decodes documents with the same validation as a Git snapshot.
func clusterSet(t *testing.T, docs ...string) manifest.Set {
	t.Helper()
	set, err := manifest.DecodeCluster("lab", []string{"node-a", "node-b"}, strings.NewReader(strings.Join(docs, "\n---\n")))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func volumeOn(name string, member manifest.MemberEnrollment) manifest.Identity {
	return manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "lab", Pool: "local", Name: name, Member: member.ID.String()}
}

func instanceKey(name string) manifest.Identity {
	return manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: name}
}

func compileMembers(set manifest.Set, members []manifest.MemberEnrollment) (*graph, error) {
	return compileMemberGraph(set, "lab", []string{"local"}, reconcile.LaunchConfig{}, members)
}

func TestStandaloneGraphRejectsInstanceAndVolumePlacement(t *testing.T) {
	placement := &manifest.Placement{Member: "node-a"}
	for name, set := range map[string]manifest.Set{
		"instance": {Instances: []manifest.Instance{{Metadata: manifest.Metadata{Project: "lab", Name: "app"}, Spec: manifest.InstanceSpec{Placement: placement}}}},
		"volume":   {StorageVolumes: []manifest.StorageVolume{{Metadata: manifest.Metadata{Project: "lab", Name: "data"}, Spec: manifest.StorageVolumeSpec{Pool: "local", Placement: placement}}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := compileGraph(set, "lab", []string{"local"}, reconcile.LaunchConfig{}); !errors.Is(err, errSnapshotScope) {
				t.Fatalf("standalone graph accepted placement: %v", err)
			}
		})
	}
}

func TestClusterGraphRequiresPlacementOnEnrolledMemberWithoutDefault(t *testing.T) {
	on := func(member string) *manifest.Placement {
		if member == "" {
			return nil
		}
		return &manifest.Placement{Member: member}
	}
	instance := func(member string) manifest.Set {
		return manifest.Set{Instances: []manifest.Instance{{Metadata: manifest.Metadata{Project: "lab", Name: "app"}, Spec: manifest.InstanceSpec{Placement: on(member)}}}}
	}
	volume := func(member string) manifest.Set {
		return manifest.Set{StorageVolumes: []manifest.StorageVolume{{Metadata: manifest.Metadata{Project: "lab", Name: "data"}, Spec: manifest.StorageVolumeSpec{Pool: "local", Placement: on(member)}}}}
	}
	for name, set := range map[string]manifest.Set{
		"instance without placement": instance(""),
		"volume without placement":   volume(""),
		"instance on unenrolled":     instance("node-c"),
		"volume on unenrolled":       volume("node-c"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := compileMembers(set, memberFixture()); !errors.Is(err, errSnapshotScope) {
				t.Fatalf("cluster graph accepted missing or foreign placement: %v", err)
			}
		})
	}
}

func TestClusterGraphKeysSameNamedVolumesByMemberAndExposesNodeMember(t *testing.T) {
	members := memberFixture()
	set := clusterSet(t,
		instanceDoc("app-a", "node-a", "", "data"), instanceDoc("app-b", "node-b", "", "data"),
		volumeDoc("data", "node-a"), volumeDoc("data", "node-b"))
	g, err := compileMembers(set, members)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.nodes) != 4 {
		t.Fatalf("expected two instance and two member-local volume nodes, got %v", slices.Sorted(maps.Keys(g.nodes)))
	}
	for i, member := range members {
		volume, ok := g.nodes[nativeID(volumeOn("data", member))]
		if !ok || volume.key != volumeOn("data", member) {
			t.Fatalf("volume on %s is not keyed by its enrollment: %+v", member.Name, volume.key)
		}
		if got, placed := volume.Member(); !placed || got != member {
			t.Fatalf("volume node member = %+v, %v; want %+v", got, placed, member)
		}
		app := instanceKey([]string{"app-a", "app-b"}[i])
		instance, ok := g.nodes[nativeID(app)]
		if !ok || instance.key != app {
			t.Fatalf("instance key must stay project-wide: %+v", instance.key)
		}
		if got, placed := instance.Member(); !placed || got != member {
			t.Fatalf("instance node member = %+v, %v; want %+v", got, placed, member)
		}
		if !slices.Contains(instance.requires, observation(volumeOn("data", member))) {
			t.Fatalf("mount on %s does not resolve on the instance member: %+v", member.Name, instance.requires)
		}
		if routes := g.routes[eventKey{statusType, nativeID(volumeOn("data", member))}]; !slices.Equal(routes, []string{nativeID(app)}) {
			t.Fatalf("volume status on %s routes to %v", member.Name, routes)
		}
	}
}

func TestClusterGraphRoutesObservationAndCoverageByMember(t *testing.T) {
	members := memberFixture()
	set := clusterSet(t, instanceDoc("app", "node-a", "", "data"), volumeDoc("data", "node-a"), volumeDoc("data", "node-b"))
	g, err := compileMembers(set, members)
	if err != nil {
		t.Fatal(err)
	}
	app := nativeID(instanceKey("app"))
	onA, onB := observation(volumeOn("data", members[0])), observation(volumeOn("data", members[1]))
	if routes := g.routes[eventKey{onA.Kind, onA.Pointer().ID()}]; !slices.Contains(routes, app) {
		t.Fatalf("node-a volume observation does not reach its instance: %v", routes)
	}
	if routes := g.routes[eventKey{onB.Kind, onB.Pointer().ID()}]; slices.Contains(routes, app) {
		t.Fatalf("node-b volume observation reached a node-a instance: %v", routes)
	}
	if routes := g.routes[eventKey{observer.CoverageType, onB.Scope.CoveragePointer().ID()}]; slices.Contains(routes, app) {
		t.Fatalf("node-b coverage reached a node-a instance: %v", routes)
	}
	self := g.nodes[app].observation()
	if self.Member != members[0].ID.String() {
		t.Fatalf("instance is not observed in its member inventory: %+v", self)
	}
	if routes := g.routes[eventKey{self.Kind, self.Pointer().ID()}]; !slices.Contains(routes, app) {
		t.Fatalf("member-scoped instance observation is not routed: %v", routes)
	}
	unscoped := observation(instanceKey("app"))
	if routes := g.routes[eventKey{unscoped.Kind, unscoped.Pointer().ID()}]; len(routes) != 0 {
		t.Fatalf("instance observation without member location was routed: %v", routes)
	}
}

func TestClusterGraphRejectsCrossMemberMount(t *testing.T) {
	members := memberFixture()
	devices := map[string]map[string]string{"data": {"type": "disk", "pool": "local", "source": "data", "path": "/data"}}
	set := manifest.Set{
		Instances: []manifest.Instance{{Metadata: manifest.Metadata{Project: "lab", Name: "app"},
			Spec: manifest.InstanceSpec{Placement: &manifest.Placement{Member: "node-a"}, Incus: manifest.InstanceFields{Devices: &devices}}}},
		StorageVolumes: []manifest.StorageVolume{{Metadata: manifest.Metadata{Project: "lab", Name: "data"},
			Spec: manifest.StorageVolumeSpec{Pool: "local", Placement: &manifest.Placement{Member: "node-b"}}}},
	}
	if _, err := compileMembers(set, members); !errors.Is(err, errSnapshotScope) {
		t.Fatalf("mount of a volume on another member accepted: %v", err)
	}
}

func TestClusterGraphResolvesDependenciesOnInstanceMemberUnlessQualified(t *testing.T) {
	members := memberFixture()
	deps := `, dependsOn: [{kind: StorageVolume, pool: local, name: data}, {kind: StorageVolume, pool: local, name: seed, member: node-b}, {kind: Instance, name: db}]`
	docs := []string{
		instanceDoc("app", "node-a", deps), instanceDoc("db", "node-b", ""),
		volumeDoc("data", "node-a"), volumeDoc("data", "node-b"), volumeDoc("seed", "node-b"),
	}
	g, err := compileMembers(clusterSet(t, docs...), members)
	if err != nil {
		t.Fatal(err)
	}
	n := g.nodes[nativeID(instanceKey("app"))]
	db := observation(instanceKey("db"))
	db.Member = members[1].ID.String()
	for _, want := range []observer.Key{observation(volumeOn("data", members[0])), observation(volumeOn("seed", members[1])), db} {
		if !slices.Contains(n.requires, want) {
			t.Fatalf("missing member-resolved dependency %+v in %+v", want, n.requires)
		}
	}
	if slices.Contains(n.requires, observation(volumeOn("data", members[1]))) {
		t.Fatal("unqualified volume dependency resolved on another member")
	}
	if routes := g.routes[eventKey{statusType, nativeID(volumeOn("seed", members[1]))}]; !slices.Contains(routes, nativeID(instanceKey("app"))) {
		t.Fatalf("qualified ordering dependency is not routed by member: %v", routes)
	}
	// Without data on node-a the unqualified reference has no same-member target.
	set := clusterSet(t, docs...)
	set.StorageVolumes = slices.DeleteFunc(set.StorageVolumes, func(v manifest.StorageVolume) bool {
		return v.Metadata.Name == "data" && v.Spec.Placement.Member == "node-a"
	})
	if _, err := compileMembers(set, members); !errors.Is(err, errSnapshotScope) {
		t.Fatalf("unqualified dependency fell back to another member: %v", err)
	}
}

func TestStandaloneGraphKeepsMemberlessKeysAndNodes(t *testing.T) {
	set, err := manifest.Decode("test", strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	g, err := compileGraph(set, "test", []string{"local"}, reconcile.LaunchConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := g.nodes["StorageVolume/test/local/data"]; !ok {
		t.Fatalf("standalone volume ID changed: %v", slices.Sorted(maps.Keys(g.nodes)))
	}
	for id, n := range g.nodes {
		if _, placed := n.Member(); placed || n.key.Member != "" || n.observation().Member != "" {
			t.Fatalf("standalone node %s carries a member", id)
		}
	}
}

func clusterSource(t *testing.T, members []manifest.MemberEnrollment, previous manifest.Set) (*sourceController, journal.Revision) {
	t.Helper()
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	store, err := journal.InitializeCluster(t.Context(), filepath.Join(t.TempDir(), "journal"), binding, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rev, err := store.ActivateDesiredSnapshot(t.Context(), journal.Revision{}, strings.Repeat("a", 40), previous, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &sourceController{store: store, project: "lab", pools: []string{"local"}, members: members}, rev
}

func TestClusterSourceAcceptRejectsInPlaceMemberChangeOfOwnedObjects(t *testing.T) {
	members := memberFixture()
	// Unchanged padding keeps every candidate clear of the shrink limit.
	keep := []string{volumeDoc("keep-1", "node-a"), volumeDoc("keep-2", "node-a")}
	previous := clusterSet(t, append([]string{instanceDoc("app", "node-a", "", "data"), volumeDoc("data", "node-a")}, keep...)...)
	for _, tc := range []struct {
		name   string
		docs   []string
		reason string
	}{
		{"unchanged", []string{instanceDoc("app", "node-a", "", "data"), volumeDoc("data", "node-a")}, ""},
		{"instance moved", []string{instanceDoc("app", "node-b", ""), volumeDoc("data", "node-a")}, "placement_change_rejected"},
		{"volume moved", []string{instanceDoc("app", "node-a", ""), volumeDoc("data", "node-b")}, "placement_change_rejected"},
		{"independent same-named volume added", []string{instanceDoc("app", "node-a", "", "data"), volumeDoc("data", "node-a"), volumeDoc("data", "node-b")}, ""},
		{"volume removed", []string{instanceDoc("app", "node-a", "")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, rev := clusterSource(t, members, previous)
			active, err := s.restore(t.Context())
			if err != nil || active.Revision != rev {
				t.Fatalf("restore: %+v, %v", active, err)
			}
			var files [][]byte
			for _, doc := range append(tc.docs, keep...) {
				files = append(files, []byte(doc))
			}
			candidate := gitsource.ClusterSnapshotFromFiles(strings.Repeat("b", 40), "lab", []string{"node-a", "node-b"}, files)
			next, handoff := s.accept(t.Context(), active, candidate)
			if handoff != nil || next.Reason != tc.reason || next.Fresh != (tc.reason == "") {
				t.Fatalf("accept = fresh %v, reason %q; want reason %q", next.Fresh, next.Reason, tc.reason)
			}
			if tc.reason != "" && next.Revision != rev {
				t.Fatalf("rejected candidate changed the active revision: %+v", next.Revision)
			}
		})
	}
	t.Run("stale predecessor is not a placement change", func(t *testing.T) {
		s, _ := clusterSource(t, members, previous)
		stale := sourceSpec{}
		candidate := gitsource.ClusterSnapshotFromFiles(strings.Repeat("b", 40), "lab", []string{"node-a", "node-b"}, [][]byte{[]byte(volumeDoc("data", "node-b"))})
		if next, _ := s.accept(t.Context(), stale, candidate); next.Reason != "candidate_rejected" {
			t.Fatalf("stale activation reported %q", next.Reason)
		}
	})
}

func observedInstanceAt(t *testing.T, st state.State, target observer.Key) {
	t.Helper()
	item := &observer.ObservedInstance{}
	*item.Metadata() = target.Pointer()
	item.TypedSpec().Observation = observer.Observation{Key: target}
	item.TypedSpec().InstanceType = "container"
	if err := st.Create(t.Context(), item); err != nil {
		t.Fatal(err)
	}
	coverage := observer.CoverageSpec{Scope: target.Scope, Connected: true, Complete: true, LastSuccess: time.Now().Add(-time.Second)}
	if err := st.Create(t.Context(), observer.NewCoverage(coverage)); err != nil {
		t.Fatal(err)
	}
}

func TestClusterReadbackUsesPlacedInstanceMemberObservation(t *testing.T) {
	members := memberFixture()
	g, err := compileMembers(clusterSet(t, instanceDoc("app", "node-a", "")), members)
	if err != nil {
		t.Fatal(err)
	}
	id := nativeID(instanceKey("app"))
	st := state.WrapCore(inmem.NewState())
	observedInstanceAt(t, st, g.nodes[id].observation())
	for _, scope := range []observer.Scope{
		{Project: "lab", Kind: observer.ProfileType},
		{Project: "lab", Kind: observer.InstanceType, Member: members[1].ID.String()},
	} {
		coverage := observer.CoverageSpec{Scope: scope, Connected: true, Complete: true, LastSuccess: time.Now().Add(-time.Second)}
		if err := st.Create(t.Context(), observer.NewCoverage(coverage)); err != nil {
			t.Fatal(err)
		}
	}
	p := &statusPublisher{runtime: &Runtime{st: st}, project: "lab"}
	active := sourceSpec{graph: g}
	if item := p.nativeResource(t.Context(), active, id, g.nodes[id], journal.Entry{}, actionStatus{}, nil, false); item.Observed.State != "Present" {
		t.Fatalf("placed instance readback = %q, want Present", item.Observed.State)
	}
	if !p.coverageComplete(t.Context(), g) {
		t.Fatal("member instance coverage is not what the graph requires")
	}
	// A project-wide instance scope is not required in cluster mode, and the
	// other enrolled member's inventory still is.
	g.members = append(g.members, manifest.MemberEnrollment{Name: "node-c", ID: uuid.New()})
	if p.coverageComplete(t.Context(), g) {
		t.Fatal("coverage complete without every member instance inventory")
	}
}

func TestClusterRetirementProvesAbsenceOnlyOnRecordedMember(t *testing.T) {
	members := memberFixture()
	g, err := compileMembers(clusterSet(t, volumeDoc("data", "node-a")), members)
	if err != nil {
		t.Fatal(err)
	}
	retired := instanceKey("old")
	pinned := journal.Entry{Key: retired, Applied: &journal.Applied{Member: members[0].ID.String()}}
	present := observation(retired)
	present.Member = members[0].ID.String()
	st := state.WrapCore(inmem.NewState())
	q := &workQueue{st: st}
	if absent, err := q.retiredObservationAbsent(t.Context(), g, pinned); !absent || err != nil {
		t.Fatalf("unobserved retired instance not absent: %v, %v", absent, err)
	}
	observedInstanceAt(t, st, present)
	if absent, err := q.retiredObservationAbsent(t.Context(), g, pinned); absent || err != nil {
		t.Fatalf("instance observed on its member treated as absent: %v, %v", absent, err)
	}
	if absent, _ := q.retiredObservationAbsent(t.Context(), g, journal.Entry{Key: retired}); absent {
		t.Fatal("retired instance without a recorded member treated as absent")
	}
}

func TestClusterRestorePublishesMemberKeyedGraph(t *testing.T) {
	members := memberFixture()
	s, rev := clusterSource(t, members, clusterSet(t, volumeDoc("data", "node-b")))
	restored, err := s.restore(t.Context())
	if err != nil || restored.Revision != rev || restored.graph == nil {
		t.Fatalf("cluster restore: %+v, %v", restored, err)
	}
	if _, ok := restored.graph.nodes[nativeID(volumeOn("data", members[1]))]; !ok {
		t.Fatal("restored graph is not keyed by member")
	}
}

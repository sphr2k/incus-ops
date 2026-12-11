package engine

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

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

func TestClusterSourceRejectsInPlaceMemberChangeOfOwnedObjects(t *testing.T) {
	members := memberFixture()
	previous := clusterSet(t, instanceDoc("app", "node-a", "", "data"), volumeDoc("data", "node-a"))
	s, rev := clusterSource(t, members, previous)
	for _, tc := range []struct {
		name   string
		docs   []string
		reject bool
	}{
		{"unchanged", []string{instanceDoc("app", "node-a", "", "data"), volumeDoc("data", "node-a")}, false},
		{"instance moved", []string{instanceDoc("app", "node-b", ""), volumeDoc("data", "node-a")}, true},
		{"volume moved", []string{volumeDoc("data", "node-b")}, true},
		{"independent same-named volume added", []string{instanceDoc("app", "node-a", "", "data"), volumeDoc("data", "node-a"), volumeDoc("data", "node-b")}, false},
		{"volume removed", []string{instanceDoc("app", "node-a", "")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := clusterSet(t, tc.docs...)
			if _, err := s.compileGraph(next); err != nil {
				t.Fatalf("fixture must compile: %v", err)
			}
			if err := s.checkPlacementTransition(t.Context(), rev, next); (err != nil) != tc.reject {
				t.Fatalf("reject = %v, want %v: %v", err != nil, tc.reject, err)
			}
		})
	}
	if err := s.checkPlacementTransition(t.Context(), journal.Revision{}, previous); !errors.Is(err, journal.ErrStale) {
		t.Fatalf("placement check ran against a stale predecessor: %v", err)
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

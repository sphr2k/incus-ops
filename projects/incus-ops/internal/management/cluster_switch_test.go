package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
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

func (n *fakeNative) GetPool(_ context.Context, name string) (*api.StoragePool, string, error) {
	if !slices.Contains(n.pools, name) {
		return nil, "", api.StatusErrorf(http.StatusNotFound, "not found")
	}
	return &api.StoragePool{Name: name, Driver: "dir", Locations: slices.Clone(n.members)}, "", nil
}

func (n *fakeNative) CheckMemberStartup(_ context.Context, name string, pools []string) error {
	n.startups = append(n.startups, name+"="+strings.Join(pools, ","))
	if !slices.Contains(n.members, name) {
		return incusapi.ErrClusterMember
	}
	return n.startupErr
}

// EnsureMemberEnrollment follows incusapi: a marker is kept, a different
// want fails, and create marks an unmarked member.
func (n *fakeNative) EnsureMemberEnrollment(_ context.Context, name string, want uuid.UUID, create bool) (uuid.UUID, error) {
	if !slices.Contains(n.members, name) {
		return uuid.Nil, api.StatusErrorf(http.StatusNotFound, "not found")
	}
	if current := n.markers[name]; current != uuid.Nil {
		if want != uuid.Nil && want != current {
			return uuid.Nil, fmt.Errorf("%w: member %s carries another enrollment", incusapi.ErrClusterMember, name)
		}
		return current, nil
	}
	if !create {
		return uuid.Nil, fmt.Errorf("%w: member %s", incusapi.ErrMemberUnenrolled, name)
	}
	if want == uuid.Nil {
		want = uuid.New()
	}
	if n.markers == nil {
		n.markers = make(map[string]uuid.UUID)
	}
	n.markers[name] = want
	n.markerWrites++
	return want, nil
}

const switchBlock = `  cluster:
    standaloneMember: xps
    members:
      - name: xps
        pools: [local]
      - name: oci
        pools: [local]
        broker: {address: "10.20.0.12:7443"}
`

// clusterManagementYAML is managementYAML on the overlay network with the
// roles placed on xps and the cluster block.
func clusterManagementYAML(block string) string {
	doc := managementYAML("overlay", "")
	doc = strings.ReplaceAll(doc, "  powerState: Running\n", "  powerState: Running\n  placement: {member: xps}\n")
	return strings.Replace(doc, "  brokerProviders: [broker-files]\n", "  brokerProviders: [broker-files]\n"+block, 1)
}

// clusterFixture stages the handoff that switches a reconciler running with
// -cluster-member xps to cluster mode. checked collects every config the
// target runtime was asked to accept.
func clusterFixture(t *testing.T, block string) (Plan, *fakeNative, Coordinator, *[][]byte) {
	t.Helper()
	image := strings.Repeat("c", 64)
	previous := decodeSet(t, managementYAML("overlay", ""))
	desired := decodeSet(t, clusterManagementYAML(block))
	transition, err := desired.ManagementTransition(previous)
	if err != nil || !transition.Cluster || transition.ImageChanged {
		t.Fatalf("unexpected transition %+v: %v", transition, err)
	}
	identity, err := desired.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := manifest.EncodeSnapshot(desired)
	if err != nil {
		t.Fatal(err)
	}
	p := Plan{
		Owner: uuid.New(), Bootstrap: strings.Repeat("a", 40), PreviousCommit: strings.Repeat("b", 40),
		Commit: strings.Repeat("c", 40), From: strings.Repeat("a", 64), To: identity,
		FromImage: image, ToImage: image, Architecture: "x86_64", Reconciler: "controller", Broker: "secrets",
		Snapshot: snapshot, Phase: staged, IdentityScheme: manifest.ManagementIdentityScheme, Cluster: true,
	}
	n := &fakeNative{instances: make(map[string]*api.Instance), rebuilds: make(map[string]int), usable: true,
		members: []string{"xps", "oci"}, pools: []string{"local"}}
	for _, r := range p.roles() {
		entry := incusapi.BootstrapBinary + " " + r.mode + " run"
		if r.mode == "reconcile" {
			entry += " -cluster-member xps -management-identity " + p.From + " -bootstrap-state-dir /ops-handoff"
		}
		n.instances[r.name] = &api.Instance{Name: r.name, Type: "container", StatusCode: api.Running, Location: "xps", InstancePut: api.InstancePut{
			Architecture: p.Architecture,
			Config: api.ConfigMap{"image.type": "oci", "volatile.base_image": image, "oci.entrypoint": entry,
				incusapi.BootstrapOwnerKey: p.Owner.String(), incusapi.BootstrapIdentityKey: p.From},
			Devices: api.DevicesMap{
				"eth0":  {"type": "nic", "network": "overlay", "name": "eth0"},
				"state": {"type": "disk", "path": "/ops-state", "source": "ops-" + r.mode, "pool": "local"},
			},
		}}
	}
	n.owner = p.Owner
	withLegacyCredentials(n, n.instances[p.Reconciler])
	if p.ReconcilerSpec, err = roleHash(n.instances[p.Reconciler], p, "reconcile"); err != nil {
		t.Fatal(err)
	}
	if p.BrokerSpec, err = roleHash(n.instances[p.Broker], p, "broker"); err != nil {
		t.Fatal(err)
	}
	if !p.valid() {
		t.Fatal("a cluster-only plan is invalid")
	}
	checked := new([][]byte)
	c := Coordinator{Writer: n, CheckClusterConfig: func(data []byte) error {
		*checked = append(*checked, bytes.Clone(data))
		var file struct {
			StandaloneMember string `json:"standaloneMember"`
		}
		if err := json.Unmarshal(data, &file); err != nil || file.StandaloneMember != "xps" {
			return errors.New("unexpected cluster config")
		}
		return nil
	}}
	return p, n, c, checked
}

func TestHandoffSwitchesASingleMemberReconcilerToClusterMode(t *testing.T) {
	ctx := t.Context()
	p, n, c, checked := clusterFixture(t, switchBlock)
	root := openTestRoot(t, t.TempDir())
	epoch := uuid.New()
	current := policy.Revision{Epoch: epoch, Generation: 3, Hash: strings.Repeat("a", 64)}
	control := new(fakeControlStatus)
	setStatus := func(session uuid.UUID) {
		control.status = &pb.BrokerStatus{Session: session.String(), Accepted: brokercontrol.Revision(current),
			Active: brokercontrol.Revision(current), Ready: true, ObservedAtUnixNano: time.Now().UnixNano()}
	}
	setStatus(uuid.New())
	if err := policy.WriteFile(root, bootstrap.HandoffFile, marker(p, p.From), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writePlan(root, p); err != nil {
		t.Fatal(err)
	}
	if err := c.checkCluster(ctx, p); err != nil {
		t.Fatalf("the scheduler refuses the switch: %v", err)
	}
	if n.markerWrites != 0 || len(*checked) != 1 || !slices.Equal(n.startups, []string{"xps=local"}) {
		t.Fatalf("the scheduler's check wrote markers or skipped a runtime check: %v", n.startups)
	}
	w := upgradeWorker{Coordinator: c, root: root, rpc: control, epoch: epoch}
	step := func(expected phase) {
		t.Helper()
		onDisk, err := ReadPlan(root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.step(ctx, onDisk); err != nil {
			t.Fatalf("step %s: %v", onDisk.Phase, err)
		}
		if onDisk, err = ReadPlan(root); err != nil || onDisk.Phase != expected {
			t.Fatalf("phase = %s (%v), want %s", onDisk.Phase, err, expected)
		}
	}
	step(fenced)
	// Fencing marked both members, but the running reconciler sees no
	// config until it is stopped.
	if n.markerWrites != 2 || n.markers["xps"] == uuid.Nil || n.markers["oci"] == uuid.Nil || n.markers["xps"] == n.markers["oci"] {
		t.Fatalf("members not marked: %v", n.markers)
	}
	if _, err := policy.ReadFile(root, manifest.ClusterConfigName, 1<<16); err == nil {
		t.Fatal("the config was staged while the old reconciler ran")
	}
	step(broker)
	time.Sleep(time.Millisecond)
	setStatus(uuid.New())
	step(released)
	step(released) // Start the reconciler.
	if err := MarkOnline(root, p); err != nil {
		t.Fatal(err)
	}
	step(complete)

	reconciler := n.instances[p.Reconciler]
	entry := reconciler.Config["oci.entrypoint"]
	if !strings.Contains(entry, " -cluster-config /ops-handoff/cluster-config.json ") || strings.Contains(entry, "-cluster-member") ||
		!strings.Contains(entry, "-management-identity "+p.To) || reconciler.Config[incusapi.BootstrapIdentityKey] != p.To ||
		reconciler.StatusCode != api.Running || n.rebuilds[p.Reconciler] != 0 {
		t.Fatalf("reconciler not switched: %q", entry)
	}
	if broker := n.instances[p.Broker].Config["oci.entrypoint"]; strings.Contains(broker, "-cluster") {
		t.Fatalf("the broker took a cluster flag: %q", broker)
	}
	desired, err := p.Desired()
	if err != nil {
		t.Fatal(err)
	}
	want, err := desired.Cluster().ConfigFile(n.markers)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := policy.ReadFile(root, manifest.ClusterConfigName, 1<<16)
	if err != nil || !bytes.Equal(staged, want) {
		t.Fatalf("staged config = %s (%v), want %s", staged, err, want)
	}

	// Every part is idempotent: markers are kept, the config is staged with
	// the same bytes, and a switched reconciler stays switched.
	before := n.markers["oci"]
	if err := w.markMembers(ctx, p); err != nil || n.markerWrites != 2 || n.markers["oci"] != before {
		t.Fatalf("marking again changed the markers: %v", err)
	}
	if err := w.stageClusterConfig(ctx, desired.Cluster()); err != nil {
		t.Fatal(err)
	}
	if again, err := policy.ReadFile(root, manifest.ClusterConfigName, 1<<16); err != nil || !bytes.Equal(again, want) {
		t.Fatal("staging again changed the config")
	}
	argv, err := roleArgs(reconciler, "reconcile")
	if err != nil {
		t.Fatal(err)
	}
	if switched, err := switchToCluster(argv, desired.Cluster()); err != nil || !slices.Equal(switched, argv) {
		t.Fatalf("switching a switched reconciler changed it: %v", err)
	}
	if hash, err := roleHash(reconciler, p, "reconcile"); err != nil || hash != p.ReconcilerSpec {
		t.Fatal("the staged hash does not identify the switched reconciler")
	}
	if !clusterSwitched(reconciler, desired.Cluster()) {
		t.Fatal("the switched reconciler does not verify")
	}
}

func TestClusterSwitchFailsClosedBeforeFencing(t *testing.T) {
	ctx := t.Context()
	foreign := uuid.New()
	pinned := strings.Replace(switchBlock, "- name: oci\n", "- name: oci\n        enrollment: "+uuid.New().String()+"\n", 1)
	for _, tc := range []struct {
		name  string
		block string
		edit  func(*fakeNative, *Coordinator)
	}{
		{"declared enrollment differs from the marker", pinned, func(n *fakeNative, _ *Coordinator) { n.markers = map[string]uuid.UUID{"oci": foreign} }},
		{"two members carry one marker", switchBlock, func(n *fakeNative, _ *Coordinator) {
			n.markers = map[string]uuid.UUID{"oci": foreign, "xps": foreign}
		}},
		{"member missing from the cluster", switchBlock, func(n *fakeNative, _ *Coordinator) { n.members = []string{"xps"} }},
		{"pool missing", switchBlock, func(n *fakeNative, _ *Coordinator) { n.pools = nil }},
		{"standalone member fails the successor's startup check", switchBlock, func(n *fakeNative, _ *Coordinator) {
			n.startupErr = fmt.Errorf("%w: pool local is not a dir pool", incusapi.ErrClusterMember)
		}},
		{"roles on another member", switchBlock, func(n *fakeNative, _ *Coordinator) { n.instances["secrets"].Location = "oci" }},
		{"reconciler scoped to another member", switchBlock, func(n *fakeNative, _ *Coordinator) {
			reconciler := n.instances["controller"]
			reconciler.Config["oci.entrypoint"] = strings.Replace(reconciler.Config["oci.entrypoint"], "-cluster-member xps", "-cluster-member oci", 1)
		}},
		{"management pool not approved", switchBlock, func(n *fakeNative, _ *Coordinator) {
			for _, device := range n.instances["controller"].Devices {
				if strings.HasPrefix(device["source"], "ops-") {
					device["pool"] = "other"
				}
			}
		}},
		{"runtime rejects the config", switchBlock, func(_ *fakeNative, c *Coordinator) {
			c.CheckClusterConfig = func([]byte) error { return errors.New("broker of cluster member oci has no certificate pin") }
		}},
		{"release cannot check the config", switchBlock, func(_ *fakeNative, c *Coordinator) { c.CheckClusterConfig = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, n, c, _ := clusterFixture(t, tc.block)
			root := openTestRoot(t, t.TempDir())
			if err := policy.WriteFile(root, bootstrap.HandoffFile, marker(p, p.From), 0600); err != nil {
				t.Fatal(err)
			}
			if err := writePlan(root, p); err != nil {
				t.Fatal(err)
			}
			tc.edit(n, &c)
			entry := n.instances["controller"].Config["oci.entrypoint"]
			markers := len(n.markers)
			w := upgradeWorker{Coordinator: c, root: root, rpc: new(fakeControlStatus), epoch: uuid.New()}
			if next, err := w.step(ctx, p); err == nil || next != staged {
				t.Fatalf("switch fenced: %s %v", next, err)
			}
			if onDisk, err := ReadPlan(root); err != nil || onDisk.Phase != staged {
				t.Fatal("the plan left the staged phase")
			}
			if n.markerWrites != 0 || len(n.markers) != markers {
				t.Fatalf("a refused switch wrote markers: %v", n.markers)
			}
			if n.instances["controller"].Config["oci.entrypoint"] != entry || n.instances["controller"].StatusCode != api.Running {
				t.Fatal("a refused switch changed the reconciler")
			}
			if err := c.checkCluster(ctx, p); err == nil {
				t.Fatal("the scheduler admits the switch")
			}
		})
	}
	// An existing marker is adopted, and a declared enrollment is written.
	p, n, c, _ := clusterFixture(t, pinned)
	n.markers = map[string]uuid.UUID{"xps": foreign}
	if err := c.markMembers(ctx, p); err != nil {
		t.Fatal(err)
	}
	desired, _ := p.Desired()
	if n.markers["xps"] != foreign || n.markers["oci"].String() != desired.Cluster().Member("oci").Enrollment || n.markerWrites != 1 {
		t.Fatalf("markers not adopted and declared: %v", n.markers)
	}
}

func TestStandaloneSnapshotLeavesTheReconcilerScoped(t *testing.T) {
	argv := []string{incusapi.BootstrapBinary, "reconcile", "run", "-cluster-member", "xps", "-bootstrap-state-dir", "/ops-handoff"}
	if switched, err := switchToCluster(argv, nil); err != nil || !slices.Equal(switched, argv) {
		t.Fatalf("a standalone snapshot switched the reconciler: %v %v", switched, err)
	}
	if !slices.Equal(beforeClusterSwitch(argv, nil), argv) {
		t.Fatal("a standalone snapshot changed the hashed reconciler")
	}
	p, n, c, checked := clusterFixture(t, switchBlock)
	p.Snapshot, _ = manifest.EncodeSnapshot(decodeSet(t, managementYAML("overlay", "")))
	n.pools, n.members = nil, nil
	if err := c.checkCluster(t.Context(), p); err != nil || len(*checked) != 0 {
		t.Fatalf("a standalone snapshot ran cluster checks: %v", err)
	}
	if err := c.markMembers(t.Context(), p); err != nil || n.markerWrites != 0 {
		t.Fatalf("a standalone snapshot marked members: %v", err)
	}
	// A reconciler without a handoff directory cannot read a staged config.
	if _, err := switchToCluster(argv[:5], decodeSet(t, clusterManagementYAML(switchBlock)).Cluster()); err == nil {
		t.Fatal("switched a reconciler without a handoff directory")
	}
}

// A removal of an empty member is a cluster handoff that restages the config
// without the member, so the successor starts with the shorter enrollment.
func TestMemberRemovalStagesTheShorterClusterConfig(t *testing.T) {
	const arm = "      - name: arm\n        pools: [local]\n        broker: {address: \"10.20.0.13:7443\"}\n"
	previous := decodeSet(t, clusterManagementYAML(switchBlock+arm))
	desired := decodeSet(t, clusterManagementYAML(switchBlock))
	transition, err := desired.ManagementTransition(previous)
	if err != nil || !transition.Cluster || len(transition.Removed) != 1 || transition.Removed[0] != "arm" {
		t.Fatalf("the removal is not a cluster handoff: %+v, %v", transition, err)
	}
	n := &fakeNative{instances: make(map[string]*api.Instance), members: []string{"xps", "oci", "arm"},
		markers: map[string]uuid.UUID{"xps": uuid.New(), "oci": uuid.New()}}
	c := Coordinator{Writer: n, CheckClusterConfig: func([]byte) error { return nil }}
	w := upgradeWorker{Coordinator: c, root: openTestRoot(t, t.TempDir())}
	if err := w.stageClusterConfig(t.Context(), desired.Cluster()); err != nil {
		t.Fatal(err)
	}
	data, err := policy.ReadFile(w.root, manifest.ClusterConfigName, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Members []struct {
			Name string `json:"name"`
		} `json:"members"`
	}
	if err := json.Unmarshal(data, &file); err != nil || len(file.Members) != 2 || file.Members[0].Name != "xps" || file.Members[1].Name != "oci" {
		t.Fatalf("the staged config does not drop the removed member: %s, %v", data, err)
	}
}

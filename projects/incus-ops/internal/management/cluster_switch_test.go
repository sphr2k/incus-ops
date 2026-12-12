package management

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

const switchEnrollment = "5d0c2a6e-8f0b-4b8e-9a51-3c1f7d2e4b60"

// clusterManagementYAML is managementYAML with the roles placed on xps and a
// cluster declaration that enrolls xps and oci.
func clusterManagementYAML() string {
	doc := strings.ReplaceAll(managementYAML("bridge", ""), "\nspec:\n  source:", "\nspec:\n  placement: {member: xps}\n  source:")
	return strings.Replace(doc, "    incusClientKey: {provider: local-files, key: client.key}\n", `    incusClientKey: {provider: local-files, key: client.key}
  cluster:
    standaloneMember: xps
    members:
      - name: xps
        enrollment: `+switchEnrollment+`
        pools: [local]
      - name: oci
        enrollment: 9b7e4f12-6c3a-4d85-b0e9-1a2f3c4d5e6f
        pools: [local]
        broker:
          address: 198.51.100.20:7443
          epoch: 0f8e7d6c-5b4a-4392-8170-6e5d4c3b2a19
          pins: [`+strings.Repeat("2b", 32)+`]
`, 1)
}

// clusterSwitchFixture stages the handoff that switches a reconciler running
// as -cluster-member xps to cluster mode. Nothing else changes: the image
// and the role settings stay.
func clusterSwitchFixture(t *testing.T, dir string) (Plan, *fakeNative, *manifest.ClusterSpec) {
	t.Helper()
	image := strings.Repeat("c", 64)
	previous := decodeSet(t, managementYAML("bridge", ""))
	desired := decodeSet(t, clusterManagementYAML())
	transition, err := desired.ManagementTransition(previous)
	if err != nil {
		t.Fatal(err)
	}
	if !transition.Cluster || transition.ImageChanged {
		t.Fatalf("unexpected transition %+v", transition)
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
		pools:   map[string]*api.StoragePool{"local": {Name: "local", Driver: "dir", Locations: []string{"xps", "oci"}}},
		markers: map[string]string{"xps": switchEnrollment}}
	for _, r := range p.roles() {
		entry := incusapi.BootstrapBinary + " " + r.mode + " run"
		if r.mode == "reconcile" {
			entry += " -cluster-member xps -control-dir /ops-broker-control -bootstrap-state-dir " + dir + " -management-identity " + p.From
		}
		n.instances[r.name] = &api.Instance{Name: r.name, Type: "container", StatusCode: api.Running, Location: "xps", InstancePut: api.InstancePut{
			Architecture: p.Architecture,
			Config: api.ConfigMap{"image.type": "oci", "volatile.base_image": image, "oci.entrypoint": entry,
				incusapi.BootstrapOwnerKey: p.Owner.String(), incusapi.BootstrapIdentityKey: p.From},
			Devices: api.DevicesMap{"state": {"type": "disk", "path": "/ops-state", "source": "ops-" + r.mode, "pool": "local"}},
		}}
	}
	n.owner = p.Owner
	if p.ReconcilerSpec, err = roleHash(n.instances[p.Reconciler], p, "reconcile"); err != nil {
		t.Fatal(err)
	}
	if p.BrokerSpec, err = roleHash(n.instances[p.Broker], p, "broker"); err != nil {
		t.Fatal(err)
	}
	return p, n, desired.Cluster()
}

// runHandoff drives a staged plan to completion as the worker would.
func runHandoff(t *testing.T, p Plan, w upgradeWorker, control *fakeControlStatus) {
	t.Helper()
	epoch := w.epoch
	current := policy.Revision{Epoch: epoch, Generation: 3, Hash: strings.Repeat("a", 64)}
	setStatus := func(session uuid.UUID) {
		control.status = &pb.BrokerStatus{Session: session.String(), Accepted: brokercontrol.Revision(current),
			Active: brokercontrol.Revision(current), Ready: true, ObservedAtUnixNano: time.Now().UnixNano()}
	}
	setStatus(uuid.New())
	if err := policy.WriteFile(w.root, bootstrap.HandoffFile, marker(p, p.From), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writePlan(w.root, p); err != nil {
		t.Fatal(err)
	}
	step := func(expected phase) {
		t.Helper()
		onDisk, err := ReadPlan(w.root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.step(t.Context(), onDisk); err != nil {
			t.Fatalf("step %s: %v", onDisk.Phase, err)
		}
		if onDisk, err = ReadPlan(w.root); err != nil || onDisk.Phase != expected {
			t.Fatalf("phase = %s (%v), want %s", onDisk.Phase, err, expected)
		}
	}
	step(fenced)
	step(broker)
	time.Sleep(time.Millisecond)
	setStatus(uuid.New())
	step(released)
	step(released) // Start the reconciler.
	if err := MarkOnline(w.root, p); err != nil {
		t.Fatal(err)
	}
	step(complete)
}

func newSwitchWorker(t *testing.T, dir string, n *fakeNative) (upgradeWorker, *fakeControlStatus) {
	control := new(fakeControlStatus)
	return upgradeWorker{Coordinator: Coordinator{Writer: n, Dir: dir}, root: openTestRoot(t, dir), rpc: control, epoch: uuid.New()}, control
}

func TestClusterSwitchArgvIsIdempotentAndReversible(t *testing.T) {
	cluster := &manifest.ClusterSpec{StandaloneMember: "xps"}
	argv := []string{"/ko-app/incus-ops", "reconcile", "run", "-cluster-member", "xps", "-bootstrap-state-dir", "/ops-handoff",
		"-management-identity", "id", "-credentials-dir", "/ops-credentials"}
	switched, err := switchToCluster(argv, cluster)
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(argv)
	want[3], want[4] = "-cluster-config", "/ops-handoff/"+manifest.ClusterConfigName
	if !slices.Equal(switched, want) || argv[3] != "-cluster-member" {
		t.Fatalf("switched argv %v", switched)
	}
	if again, err := switchToCluster(switched, cluster); err != nil || !slices.Equal(again, switched) {
		t.Fatalf("switching twice changed the argv: %v %v", again, err)
	}
	if before := beforeClusterSwitch(switched, cluster); !slices.Equal(before, argv) {
		t.Fatalf("a switched reconciler does not hash as before: %v", before)
	}
	if before := beforeClusterSwitch(argv, cluster); !slices.Equal(before, argv) {
		t.Fatal("an unswitched reconciler does not hash as itself")
	}
	// A standalone declaration changes nothing.
	if same, err := switchToCluster(argv, nil); err != nil || !slices.Equal(same, argv) || !slices.Equal(beforeClusterSwitch(switched, nil), switched) {
		t.Fatal("a snapshot without a cluster declaration changed the reconciler")
	}
	for name, bad := range map[string][]string{
		"other member":     {"/ko-app/incus-ops", "reconcile", "run", "-cluster-member", "oci", "-bootstrap-state-dir", "/ops-handoff"},
		"unscoped":         {"/ko-app/incus-ops", "reconcile", "run", "-bootstrap-state-dir", "/ops-handoff"},
		"manual config":    {"/ko-app/incus-ops", "reconcile", "run", "-cluster-config", "/ops-inputs/cluster.json", "-bootstrap-state-dir", "/ops-handoff"},
		"both flags":       {"/ko-app/incus-ops", "reconcile", "run", "-cluster-member", "xps", "-cluster-config", "/ops-handoff/cluster-config.json", "-bootstrap-state-dir", "/ops-handoff"},
		"no handoff dir":   {"/ko-app/incus-ops", "reconcile", "run", "-cluster-member", "xps"},
		"relative handoff": {"/ko-app/incus-ops", "reconcile", "run", "-cluster-member", "xps", "-bootstrap-state-dir", "ops-handoff"},
	} {
		if _, err := switchToCluster(bad, cluster); err == nil {
			t.Fatalf("%s: switched a reconciler that cannot switch safely", name)
		}
	}
}

func TestUpgradeSwitchesReconcilerToClusterMode(t *testing.T) {
	dir := t.TempDir()
	p, n, cluster := clusterSwitchFixture(t, dir)
	before := map[string]string{p.Reconciler: n.instances[p.Reconciler].Config["oci.entrypoint"], p.Broker: n.instances[p.Broker].Config["oci.entrypoint"]}
	w, control := newSwitchWorker(t, dir, n)
	runHandoff(t, p, w, control)

	reconciler, broker := n.instances[p.Reconciler], n.instances[p.Broker]
	file := filepath.Join(dir, manifest.ClusterConfigName)
	entry := reconciler.Config["oci.entrypoint"]
	want := strings.Replace(before[p.Reconciler], "-cluster-member xps", "-cluster-config "+file, 1)
	want = strings.Replace(want, "-management-identity "+p.From, "-management-identity "+p.To, 1)
	if !strings.HasPrefix(entry, want+" ") || strings.Contains(entry, "-cluster-member") {
		t.Fatalf("reconciler was not switched:\n got %s\nwant %s ...", entry, want)
	}
	if broker.Config["oci.entrypoint"] != before[p.Broker] || reconciler.StatusCode != api.Running || broker.StatusCode != api.Running {
		t.Fatalf("broker changed or roles not running: %q", broker.Config["oci.entrypoint"])
	}
	staged, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	rendered, _ := cluster.ConfigFile()
	if string(staged) != string(rendered) {
		t.Fatalf("staged cluster config %s, want %s", staged, rendered)
	}
	// The staged role hash identifies the reconciler on either side of the
	// switch, and a resumed worker changes nothing.
	if hash, err := roleHash(reconciler, p, "reconcile"); err != nil || hash != p.ReconcilerSpec {
		t.Fatalf("role hash changed across the switch: %v", err)
	}
	reconciler.StatusCode = api.Stopped
	if _, err := w.replaceRoot(t.Context(), p, p.roles()[0]); err != nil || reconciler.Config["oci.entrypoint"] != entry {
		t.Fatalf("a resumed worker changed the switched reconciler: %v", err)
	}
	if err := w.stageClusterConfig(cluster); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(file); string(again) != string(rendered) {
		t.Fatal("staging the cluster config again changed it")
	}
}

func TestStandaloneSnapshotLeavesReconcilerScopeUnchanged(t *testing.T) {
	dir := t.TempDir()
	p, n := settingsFixture(t)
	reconciler := n.instances[p.Reconciler]
	reconciler.Config["oci.entrypoint"] = incusapi.BootstrapBinary + " reconcile run -cluster-member xps -bootstrap-state-dir " + dir +
		" -management-identity " + p.From
	var err error
	if p.ReconcilerSpec, err = roleHash(reconciler, p, "reconcile"); err != nil {
		t.Fatal(err)
	}
	w, control := newSwitchWorker(t, dir, n)
	runHandoff(t, p, w, control)
	if entry := n.instances[p.Reconciler].Config["oci.entrypoint"]; !strings.Contains(entry, " -cluster-member xps ") || strings.Contains(entry, "-cluster-config") {
		t.Fatalf("a snapshot without a cluster declaration changed the member scope: %s", entry)
	}
	if _, err := os.Stat(filepath.Join(dir, manifest.ClusterConfigName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a cluster config was staged without a declaration: %v", err)
	}
}

func TestClusterSwitchChecksPreconditionsBeforeFencing(t *testing.T) {
	for name, breakIt := range map[string]func(p *Plan, n *fakeNative){
		"enrollment marker missing": func(_ *Plan, n *fakeNative) { delete(n.markers, "xps") },
		"enrollment marker differs": func(_ *Plan, n *fakeNative) { n.markers["xps"] = uuid.NewString() },
		"pool missing on member":    func(_ *Plan, n *fakeNative) { n.pools["local"].Locations = []string{"xps"} },
		"pool not dir":              func(_ *Plan, n *fakeNative) { n.pools["local"].Driver = "zfs" },
		"pool absent":               func(_ *Plan, n *fakeNative) { delete(n.pools, "local") },
		"role on another member":    func(p *Plan, n *fakeNative) { n.instances[p.Broker].Location = "oci" },
		"reconciler on another member scope": func(p *Plan, n *fakeNative) {
			reconciler := n.instances[p.Reconciler]
			reconciler.Config["oci.entrypoint"] = strings.Replace(reconciler.Config["oci.entrypoint"], "-cluster-member xps", "-cluster-member oci", 1)
			p.ReconcilerSpec, _ = roleHash(reconciler, *p, "reconcile")
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			p, n, _ := clusterSwitchFixture(t, dir)
			breakIt(&p, n)
			w, _ := newSwitchWorker(t, dir, n)
			if err := policy.WriteFile(w.root, bootstrap.HandoffFile, marker(p, p.From), 0600); err != nil {
				t.Fatal(err)
			}
			if next, err := w.step(t.Context(), p); err == nil || next != staged || !errors.Is(err, errUpgrade) {
				t.Fatalf("inconsistent switch admitted: %s %v", next, err)
			}
			for _, r := range p.roles() {
				if n.instances[r.name].StatusCode != api.Running {
					t.Fatal("role stopped before the cluster check")
				}
			}
			if _, err := os.Stat(filepath.Join(dir, manifest.ClusterConfigName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("cluster config staged before fencing")
			}
		})
	}
}

func TestPlanAcceptsAClusterOnlyHandoff(t *testing.T) {
	p, _, _ := clusterSwitchFixture(t, t.TempDir())
	if !p.valid() {
		t.Fatal("cluster switch plan rejected")
	}
	p.Cluster = false
	if p.valid() {
		t.Fatal("plan without image, settings or cluster change admitted")
	}
}

func (n *fakeNative) GetPool(_ context.Context, name string) (*api.StoragePool, string, error) {
	pool, ok := n.pools[name]
	if !ok {
		return nil, "", api.StatusErrorf(404, "not found")
	}
	clone := *pool
	return &clone, "", nil
}

func (n *fakeNative) MemberEnrollment(_ context.Context, name string) (string, error) {
	return n.markers[name], nil
}

package management

import (
	"bytes"
	"context"
	"os"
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

func (n *fakeNative) ImportOCIImage(context.Context, api.InstanceSource, string, bool) (string, error) {
	return n.imported, nil
}

func (*fakeNative) OCIImageProcess(context.Context, string) (incusapi.OCIProcess, error) {
	var process incusapi.OCIProcess
	process.User.UID, process.User.GID = 1000, 1000
	return process, nil
}

func (n *fakeNative) CreateInstance(_ context.Context, req api.InstancesPost) (uuid.UUID, error) {
	config := api.ConfigMap{"volatile.base_image": req.Source.Fingerprint}
	for key, value := range req.Config {
		config[key] = value
	}
	n.instances[req.Name] = &api.Instance{Name: req.Name, Type: string(req.Type), StatusCode: api.Stopped, Location: "xps",
		InstancePut: api.InstancePut{Architecture: req.Architecture, Config: config, Devices: req.Devices, Profiles: req.Profiles}}
	return uuid.New(), nil
}

// A deployment that a handoff switched to cluster mode keeps its cluster
// block in every later revision. A revision that changes only the release
// image schedules through the real Schedule path and completes: both roles
// run the new image and the reconciler stays in cluster mode.
func TestClusterModeReleaseUpgradeSchedulesAndCompletes(t *testing.T) {
	ctx := t.Context()
	p, n, c, _ := clusterFixture(t, switchBlock)
	dir := t.TempDir()
	root := openTestRoot(t, dir)
	epoch := uuid.New()
	current := policy.Revision{Epoch: epoch, Generation: 3, Hash: strings.Repeat("a", 64)}
	control := new(fakeControlStatus)
	setStatus := func() {
		time.Sleep(time.Millisecond)
		control.status = &pb.BrokerStatus{Session: uuid.NewString(), Accepted: brokercontrol.Revision(current),
			Active: brokercontrol.Revision(current), Ready: true, ObservedAtUnixNano: time.Now().UnixNano()}
	}
	setStatus()
	// The reconciler carries the flags of a bootstrapped role, reads its
	// handoff directory at dir and mounts what the helper needs.
	for _, r := range p.roles() {
		live := n.instances[r.name]
		live.Config["oci.uid"], live.Config["oci.gid"] = "1000", "1000"
		live.Devices["root"] = map[string]string{"type": "disk", "path": "/", "pool": "local"}
		if r.mode != "reconcile" {
			continue
		}
		// The credential root stays the last argument, as bootstrap renders it.
		live.Config["oci.entrypoint"] = strings.Replace(strings.Replace(live.Config["oci.entrypoint"], "/ops-handoff", dir, 1),
			" -credentials-dir /ops-credentials",
			" -control-dir /ops-broker-control -server-cert /ops-inputs/server.crt -credentials-dir /ops-credentials", 1)
		live.Devices["handoff"] = map[string]string{"type": "disk", "path": "/ops-handoff", "source": "ops-handoff", "pool": "local"}
		live.Devices["inputs"] = map[string]string{"type": "disk", "path": "/ops-inputs", "source": "ops-inputs", "pool": "local"}
		live.Devices["control"] = map[string]string{"type": "disk", "path": "/ops-broker-control", "source": "ops-broker-control", "pool": "local"}
	}
	var err error
	if p.ReconcilerSpec, err = roleHash(n.instances[p.Reconciler], p, "reconcile"); err != nil {
		t.Fatal(err)
	}
	if p.BrokerSpec, err = roleHash(n.instances[p.Broker], p, "broker"); err != nil {
		t.Fatal(err)
	}
	c.Dir, c.Owner, c.Bootstrap = dir, p.Owner, p.Bootstrap
	if err := policy.WriteFile(root, bootstrap.HandoffFile, marker(p, p.From), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writePlan(root, p); err != nil {
		t.Fatal(err)
	}
	run := func(w upgradeWorker, identity string) {
		t.Helper()
		for range 10 {
			onDisk, err := ReadPlan(root)
			if err != nil {
				t.Fatal(err)
			}
			if onDisk.Phase == complete {
				return
			}
			if onDisk.Phase == released && n.instances[onDisk.Reconciler].StatusCode == api.Running {
				if err := MarkOnline(root, onDisk); err != nil {
					t.Fatal(err)
				}
			}
			before := onDisk.Phase
			if _, err := w.step(ctx, onDisk); err != nil {
				t.Fatalf("step %s: %v", onDisk.Phase, err)
			}
			if onDisk, _ = ReadPlan(root); onDisk.Phase == broker && before == fenced {
				setStatus()
			}
		}
		t.Fatalf("the handoff to %s did not complete", identity)
	}
	// The cluster switch.
	run(upgradeWorker{Coordinator: c, root: root, rpc: control, epoch: epoch}, p.To)
	reconciler := n.instances[p.Reconciler]
	if !clusterSwitched(reconciler, mustCluster(t, p)) {
		t.Fatalf("the switch did not complete: %q", reconciler.Config["oci.entrypoint"])
	}

	// The cluster-mode reconciler retires the switch's helper, then
	// receives a revision that changes only the release image.
	c.Identity = p.To
	if state, err := c.Maintain(ctx); err != nil || state.Pending {
		t.Fatalf("maintain after the switch: %+v %v", state, err)
	}
	previous, err := p.Desired()
	if err != nil {
		t.Fatal(err)
	}
	next := strings.Repeat("d", 64)
	n.imported = next
	desired := decodeSet(t, strings.ReplaceAll(clusterManagementYAML(switchBlock), "sha256:"+strings.Repeat("c", 64), "sha256:"+next))
	commit := strings.Repeat("e", 40)
	// Nothing is required of the other members: oci lost its marker and
	// carries its own broker, and the original member's switch-time
	// startup check would fail.
	delete(n.markers, "oci")
	n.startupErr = incusapi.ErrClusterMember
	startups, checks := len(n.startups), n.markerWrites
	if err := c.Schedule(ctx, p.Commit, commit, previous, desired); err != nil {
		t.Fatalf("the release upgrade of a cluster deployment is blocked: %v", err)
	}
	if len(n.startups) != startups || n.markerWrites != checks {
		t.Fatalf("a release upgrade ran switch-only checks: %v", n.startups[startups:])
	}
	stagedConfig := mustRead(t, root)
	upgrade, err := ReadPlan(root)
	if err != nil || upgrade.Phase != staged || upgrade.Cluster || upgrade.ToImage != next {
		t.Fatalf("staged plan = %+v (%v)", upgrade, err)
	}
	if _, err := c.Maintain(ctx); err != nil {
		t.Fatalf("maintain of the staged upgrade: %v", err)
	}
	run(upgradeWorker{Coordinator: c, root: root, rpc: control, epoch: epoch}, upgrade.To)
	for _, r := range upgrade.roles() {
		live := n.instances[r.name]
		if live.Config["volatile.base_image"] != next || live.Config[incusapi.BootstrapIdentityKey] != upgrade.To || live.StatusCode != api.Running {
			t.Fatalf("role %s was not upgraded: %v", r.name, live.Config)
		}
	}
	if !clusterSwitched(n.instances[p.Reconciler], desired.Cluster()) {
		t.Fatalf("the upgrade left cluster mode: %q", n.instances[p.Reconciler].Config["oci.entrypoint"])
	}
	if len(n.startups) != startups || n.markerWrites != checks || n.markers["oci"] != uuid.Nil {
		t.Fatal("the release upgrade checked or marked the cluster members")
	}
	if !bytes.Equal(mustRead(t, root), stagedConfig) {
		t.Fatal("the release upgrade restaged the cluster config")
	}

	// A reconciler that does not run in cluster mode cannot take a plan
	// that keeps a cluster declaration.
	n.instances[p.Reconciler].Config["oci.entrypoint"] = strings.Replace(n.instances[p.Reconciler].Config["oci.entrypoint"],
		"-cluster-config "+dir+"/"+manifest.ClusterConfigName, "-cluster-member xps", 1)
	if err := c.checkCluster(ctx, upgrade); err == nil {
		t.Fatal("a standalone reconciler passed a plan that keeps the cluster declaration")
	}
}

func mustRead(t *testing.T, root *os.Root) []byte {
	t.Helper()
	data, err := policy.ReadFile(root, manifest.ClusterConfigName, 1<<16)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func mustCluster(t *testing.T, p Plan) *manifest.ClusterSpec {
	t.Helper()
	cluster, err := desiredCluster(p)
	if err != nil || cluster == nil {
		t.Fatalf("no cluster declaration: %v", err)
	}
	return cluster
}

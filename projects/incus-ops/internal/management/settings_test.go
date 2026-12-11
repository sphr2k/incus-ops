package management

import (
	"context"
	"fmt"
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

// settingsFixture builds a staged settings-only handoff of both roles from
// network "bridge" to "overlay" with a CPU limit. Both roles carry the
// ADR-037 derived boot settings; the live roles still hold a legacy opt-out.
func settingsFixture(t *testing.T) (Plan, *fakeNative) {
	t.Helper()
	image := strings.Repeat("c", 64)
	previous := decodeSet(t, managementYAML("bridge", ""))
	desired := decodeSet(t, managementYAML("overlay", `      limits.cpu: "2"`+"\n"))
	transition, err := desired.ManagementTransition(previous)
	if err != nil {
		t.Fatal(err)
	}
	from, to := transition.From["controller"], transition.To["controller"]
	if from.Network != "bridge" || from.Config["boot.autostart"] != "true" || to.Network != "overlay" ||
		to.Config["boot.autostart"] != "true" || to.Config["boot.autorestart"] != "true" ||
		to.Config["limits.cpu"] != "2" || transition.ImageChanged {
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
		Snapshot: snapshot, Phase: staged, IdentityScheme: manifest.ManagementIdentityScheme,
		Settings: map[string]SettingsChange{"controller": {From: from, To: to}, "secrets": {From: from, To: to}},
	}
	n := &fakeNative{instances: make(map[string]*api.Instance), rebuilds: make(map[string]int), usable: true}
	for _, r := range p.roles() {
		entry := incusapi.BootstrapBinary + " " + r.mode + " run"
		if r.mode == "reconcile" {
			entry += " -management-identity " + p.From
		}
		n.instances[r.name] = &api.Instance{Name: r.name, Type: "container", StatusCode: api.Running, InstancePut: api.InstancePut{
			Architecture: p.Architecture,
			Config: api.ConfigMap{"image.type": "oci", "volatile.base_image": image, "oci.entrypoint": entry,
				"boot.autostart": "false", incusapi.BootstrapOwnerKey: p.Owner.String(), incusapi.BootstrapIdentityKey: p.From},
			Devices: api.DevicesMap{
				"eth0":  {"type": "nic", "network": "bridge", "name": "eth0"},
				"state": {"type": "disk", "path": "/ops-state", "source": "ops-" + r.mode, "pool": "local"},
			},
		}}
	}
	n.owner = p.Owner
	if p.ReconcilerSpec, err = roleHash(n.instances[p.Reconciler], p, "reconcile"); err != nil {
		t.Fatal(err)
	}
	if p.BrokerSpec, err = roleHash(n.instances[p.Broker], p, "broker"); err != nil {
		t.Fatal(err)
	}
	return p, n
}

// managementYAML declares both roles on network with the given extra role
// configuration lines. Both networks exist, so either can be selected.
func managementYAML(network, config string) string {
	role := func(name, mode string) string {
		return fmt.Sprintf(`---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata:
  name: %s
  project: test
spec:
  source:
    oci:
      registry: https://ghcr.io
      repository: example/release
      digest: sha256:%s
  networkRef: {kind: Network, name: %s}
  storagePool: local
  powerState: Running
  incus:
    type: container
    architecture: x86_64
    config:
      oci.entrypoint: /ko-app/incus-ops %s run
%s`, name, strings.Repeat("c", 64), network, mode, config)
	}
	return `apiVersion: incus-ops.io/v1alpha1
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
  name: bridge
spec:
  type: bridge
  existing: true
---
apiVersion: incus-ops.io/v1alpha1
kind: Network
metadata:
  name: overlay
spec:
  type: ovn
  existing: true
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
    name: controller
  brokerRef:
    name: secrets
  brokerProviders: [broker-files]
` + role("controller", "reconcile") + role("secrets", "broker")
}

func decodeSet(t *testing.T, doc string) manifest.Set {
	t.Helper()
	set, err := manifest.Decode("test", strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestSettingsHandoffAppliesNetworkAndConfigWithoutRebuild(t *testing.T) {
	ctx := t.Context()
	p, n := settingsFixture(t)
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
	w := upgradeWorker{Coordinator: Coordinator{Writer: n}, root: root, rpc: control, epoch: epoch}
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
	step(broker)
	time.Sleep(time.Millisecond)
	setStatus(uuid.New())
	step(released)
	step(released) // Start the reconciler.
	if err := MarkOnline(root, p); err != nil {
		t.Fatal(err)
	}
	step(complete)
	for _, r := range p.roles() {
		live := n.instances[r.name]
		if n.rebuilds[r.name] != 0 {
			t.Fatalf("role %s was rebuilt for a settings-only handoff", r.name)
		}
		if live.Devices["eth0"]["network"] != "overlay" || live.Config["boot.autostart"] != "true" ||
			live.Config["boot.autorestart"] != "true" || live.Config["limits.cpu"] != "2" || live.Config[incusapi.BootstrapIdentityKey] != p.To ||
			live.StatusCode != api.Running || live.Devices["state"]["source"] != "ops-"+r.mode {
			t.Fatalf("role %s did not converge: %+v", r.name, live.InstancePut)
		}
	}
}

func TestSettingsHandoffChecksNetworkBeforeFencing(t *testing.T) {
	p, n := settingsFixture(t)
	n.usable = false
	root := openTestRoot(t, t.TempDir())
	if err := policy.WriteFile(root, bootstrap.HandoffFile, marker(p, p.From), 0600); err != nil {
		t.Fatal(err)
	}
	w := upgradeWorker{Coordinator: Coordinator{Writer: n}, root: root, rpc: new(fakeControlStatus), epoch: uuid.New()}
	if next, err := w.step(t.Context(), p); err == nil || next != staged {
		t.Fatalf("unusable role network admitted: %s %v", next, err)
	}
	missing := p
	missing.Settings = map[string]SettingsChange{"controller": {From: p.Settings["controller"].From,
		To: manifest.RoleSettings{Network: "absent", Config: p.Settings["controller"].To.Config}}}
	n.usable = true
	if err := (Coordinator{Writer: n}).checkNetworks(t.Context(), missing); err == nil {
		t.Fatal("undeclared role network admitted")
	}
	for _, r := range p.roles() {
		if n.instances[r.name].StatusCode != api.Running {
			t.Fatal("role stopped before the network check")
		}
	}
}

func TestPlanRejectsInvalidSettings(t *testing.T) {
	p, _ := settingsFixture(t)
	if !p.valid() {
		t.Fatal("valid settings plan rejected")
	}
	bad := p
	bad.Settings = map[string]SettingsChange{"controller": {From: p.Settings["controller"].From, To: manifest.RoleSettings{
		Network: "overlay", Config: map[string]string{"security.privileged": "true"}}}}
	if bad.valid() {
		t.Fatal("non-handoff key admitted in a plan")
	}
	bad.Settings = map[string]SettingsChange{"other": p.Settings["controller"]}
	if bad.valid() {
		t.Fatal("settings for an unknown role admitted")
	}
	bad.Settings = nil
	if bad.valid() {
		t.Fatal("plan without image or settings change admitted")
	}
}

func (n *fakeNative) NetworkUsable(context.Context, manifest.Network, uuid.UUID) bool { return n.usable }

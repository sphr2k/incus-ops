package management

import (
	"context"
	"maps"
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
	"github.com/sphr2k/incus-ops/internal/managementplan"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// metricsYAML declares the management roles of managementYAML with the
// metrics consumer of the reconciler, which is a container Instance.
func metricsYAML(consumer string) string {
	doc := managementYAML("bridge", "")
	if consumer == "" {
		return doc
	}
	doc = strings.Replace(doc, "  brokerProviders: [broker-files]\n",
		"  brokerProviders: [broker-files]\n  metricsConsumerRef: {name: "+consumer+"}\n", 1)
	return doc + `---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata:
  name: ` + consumer + `
  project: test
spec:
  incus:
    type: container
`
}

// metricsFixture stages a handoff that changes only the metrics consumer of
// the reconciler from one consumer to another. An empty name means none. The
// live roles carry the previous consumer's device and switch, as bootstrap
// gives them.
func metricsFixture(t *testing.T, from, to string) (Plan, *fakeNative) {
	t.Helper()
	image := strings.Repeat("c", 64)
	previous := decodeSet(t, metricsYAML(from))
	desired := decodeSet(t, metricsYAML(to))
	transition, err := desired.ManagementTransition(previous)
	if err != nil {
		t.Fatal(err)
	}
	change := transition.From["controller"]
	if change.MetricsConsumer != from || transition.To["controller"].MetricsConsumer != to ||
		transition.From["secrets"].MetricsConsumer != "" || transition.To["secrets"].MetricsConsumer != "" || transition.ImageChanged {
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
		Settings: map[string]SettingsChange{"controller": {From: transition.From["controller"], To: transition.To["controller"]}},
	}
	n := &fakeNative{instances: make(map[string]*api.Instance), rebuilds: make(map[string]int), usable: true}
	for _, r := range p.roles() {
		entry := incusapi.BootstrapBinary + " " + r.mode + " run"
		devices := api.DevicesMap{
			"eth0":  {"type": "nic", "network": "bridge", "name": "eth0"},
			"root":  {"type": "disk", "path": "/", "pool": "local"},
			"state": {"type": "disk", "path": "/ops-state", "source": "ops-" + r.mode, "pool": "local"},
		}
		if r.mode == "reconcile" {
			entry += " -management-identity " + p.From
			if from != "" {
				entry += " " + managementplan.MetricsFlag
				devices[manifest.IncusMetricsVolume(from)] = map[string]string{"type": "disk", "pool": "local",
					"source": manifest.IncusMetricsVolume(from), "path": manifest.IncusMetricsMount, "readonly": "false"}
			}
		}
		n.instances[r.name] = &api.Instance{Name: r.name, Type: "container", StatusCode: api.Running, InstancePut: api.InstancePut{
			Architecture: p.Architecture,
			Config: api.ConfigMap{"image.type": "oci", "volatile.base_image": image, "oci.entrypoint": entry,
				"oci.uid": "65532", "oci.gid": "65532",
				"boot.autostart": "false", incusapi.BootstrapOwnerKey: p.Owner.String(), incusapi.BootstrapIdentityKey: p.From},
			Devices: devices,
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

// runHandoff drives the staged plan through fencing, the broker and the
// successor to completion, as the settings handoff does.
func runHandoff(t *testing.T, p Plan, n *fakeNative) {
	t.Helper()
	epoch := uuid.New()
	current := policy.Revision{Epoch: epoch, Generation: 3, Hash: strings.Repeat("a", 64)}
	control := new(fakeControlStatus)
	setStatus := func(session uuid.UUID) {
		control.status = &pb.BrokerStatus{Session: session.String(), Accepted: brokercontrol.Revision(current),
			Active: brokercontrol.Revision(current), Ready: true, ObservedAtUnixNano: time.Now().UnixNano()}
	}
	setStatus(uuid.New())
	root := openTestRoot(t, t.TempDir())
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
		if _, err := w.step(t.Context(), onDisk); err != nil {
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
	step(released)
	if err := MarkOnline(root, p); err != nil {
		t.Fatal(err)
	}
	step(complete)
}

// countArg counts the occurrences of arg in argv.
func countArg(argv []string, arg string) int {
	count := 0
	for _, a := range argv {
		if a == arg {
			count++
		}
	}
	return count
}

// metricsDevices returns the devices of a live role on the metrics mount.
func metricsDevices(live *api.Instance) map[string]map[string]string {
	found := make(map[string]map[string]string)
	for name, device := range live.Devices {
		if device["path"] == manifest.IncusMetricsMount {
			found[name] = device
		}
	}
	return found
}

func TestMetricsConsumerHandoffAddsSwitchAndDevice(t *testing.T) {
	p, n := metricsFixture(t, "", "exporter")
	runHandoff(t, p, n)
	live := n.instances["controller"]
	volume := manifest.IncusMetricsVolume("exporter")
	argv, err := managementplan.Args(live, "reconcile")
	if err != nil {
		t.Fatal(err)
	}
	if countArg(argv, managementplan.MetricsFlag) != 1 {
		t.Fatalf("reconciler arguments %v do not carry %s once", argv, managementplan.MetricsFlag)
	}
	want := map[string]map[string]string{volume: {"type": "disk", "pool": "local", "source": volume,
		"path": manifest.IncusMetricsMount, "readonly": "false"}}
	if got := metricsDevices(live); !maps.EqualFunc(got, want, maps.Equal[map[string]string]) {
		t.Fatalf("metrics devices = %v, want %v", got, want)
	}
	broker := n.instances["secrets"]
	if bargv, _ := managementplan.Args(broker, "broker"); slices.Contains(bargv, managementplan.MetricsFlag) || len(metricsDevices(broker)) != 0 {
		t.Fatal("broker received the metrics consumer")
	}
	if n.rebuilds["controller"] != 0 || live.StatusCode != api.Running {
		t.Fatalf("reconciler rebuilt or stopped: rebuilds %d, status %s", n.rebuilds["controller"], live.StatusCode)
	}
}

func TestMetricsConsumerHandoffRemovesSwitchAndDeviceAndKeepsVolume(t *testing.T) {
	p, n := metricsFixture(t, "exporter", "")
	runHandoff(t, p, n)
	live := n.instances["controller"]
	argv, err := managementplan.Args(live, "reconcile")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(argv, managementplan.MetricsFlag) || len(metricsDevices(live)) != 0 {
		t.Fatalf("metrics consumer survived removal: %v %v", argv, metricsDevices(live))
	}
	if live.Devices["root"]["path"] != "/" || live.Devices["state"]["source"] != "ops-reconcile" {
		t.Fatal("removal changed the other devices")
	}
	if live.Config[incusapi.BootstrapIdentityKey] != p.To {
		t.Fatalf("identity = %s, want %s", live.Config[incusapi.BootstrapIdentityKey], p.To)
	}
}

func TestMetricsConsumerHandoffReplacesTheConsumer(t *testing.T) {
	p, n := metricsFixture(t, "exporter", "other")
	runHandoff(t, p, n)
	live := n.instances["controller"]
	volume := manifest.IncusMetricsVolume("other")
	argv, err := managementplan.Args(live, "reconcile")
	if err != nil {
		t.Fatal(err)
	}
	if countArg(argv, managementplan.MetricsFlag) != 1 {
		t.Fatalf("reconciler arguments %v do not carry %s once", argv, managementplan.MetricsFlag)
	}
	got := metricsDevices(live)
	if len(got) != 1 || got[volume]["source"] != volume {
		t.Fatalf("metrics devices after replacement = %v", got)
	}
}

func TestMetricsConsumerSettingsAreIdempotent(t *testing.T) {
	p, n := metricsFixture(t, "", "exporter")
	runHandoff(t, p, n)
	live := n.instances["controller"]
	argv, err := roleArgs(live, "reconcile")
	if err != nil {
		t.Fatal(err)
	}
	change := p.Settings["controller"]
	// Applying the settings again to the completed role changes nothing: the
	// device and the switch are already in place.
	again, againArgv, err := applySettings(maps.Clone(live.Config), live.Devices, argv, change.To, change.To)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.EqualFunc(again, live.Devices, maps.Equal[map[string]string]) || !slices.Equal(againArgv, argv) {
		t.Fatal("repeated settings changed the reconciler")
	}
	if !settingsApplied(live, p, role{name: "controller", mode: "reconcile"}) || !metricsApplied(live, "reconcile", "exporter") {
		t.Fatal("completed metrics handoff is not verified as applied")
	}
}

func TestMetricsConsumerSwitchStaysBeforeTheCredentialRoot(t *testing.T) {
	argv := []string{"/ko-app/incus-ops", "reconcile", "run", "-pool", "local", "-credentials-dir", "/ops-credentials"}
	on := managementplan.SetMetricsFlag(argv, true)
	want := []string{"/ko-app/incus-ops", "reconcile", "run", "-pool", "local", managementplan.MetricsFlag, "-credentials-dir", "/ops-credentials"}
	if !slices.Equal(on, want) || !slices.Equal(managementplan.SetMetricsFlag(on, true), want) {
		t.Fatalf("switch placed as %v, want %v", on, want)
	}
	if off := managementplan.SetMetricsFlag(on, false); !slices.Equal(off, argv) {
		t.Fatalf("switch removed as %v, want %v", off, argv)
	}
	if slices.Contains(argv, managementplan.MetricsFlag) {
		t.Fatal("input argv was mutated")
	}
}

func TestMetricsConsumerPlanAcceptsOnlyTheReconciler(t *testing.T) {
	p, _ := metricsFixture(t, "", "exporter")
	if !p.valid() {
		t.Fatal("reconciler metrics plan rejected")
	}
	bad := p
	bad.Settings = map[string]SettingsChange{"secrets": {From: manifest.RoleSettings{Network: "bridge"},
		To: manifest.RoleSettings{Network: "bridge", MetricsConsumer: "exporter"}}}
	if bad.valid() {
		t.Fatal("metrics consumer admitted for the broker")
	}
}

type rootCall struct {
	pool, name, identity string
	owner                uuid.UUID
	uid, gid             uint32
	mode                 int
}

// rootRecorder records the volume provisioning of a metrics consumer.
type rootRecorder struct {
	native
	existing *api.StorageVolume
	calls    []rootCall
}

func (r *rootRecorder) GetCustomVolume(context.Context, string, string) (*api.StorageVolume, string, error) {
	if r.existing == nil {
		return nil, "", api.StatusErrorf(http.StatusNotFound, "not found")
	}
	return r.existing, "", nil
}

func (r *rootRecorder) EnsureBootstrapVolumeRoot(_ context.Context, pool, name string, owner uuid.UUID, identity string, uid, gid uint32, mode int) error {
	r.calls = append(r.calls, rootCall{pool: pool, name: name, identity: identity, owner: owner, uid: uid, gid: gid, mode: mode})
	return nil
}

func TestMetricsConsumerVolumeRootIsOwnedByTheReconciler(t *testing.T) {
	p, n := metricsFixture(t, "", "exporter")
	reconciler := n.instances["controller"]
	volume := manifest.IncusMetricsVolume("exporter")

	created := &rootRecorder{native: n}
	if err := ensureMetricsVolume(t.Context(), created, p, reconciler, "exporter"); err != nil {
		t.Fatal(err)
	}
	// The root takes the reconciler's user and group, with the bootstrap mode.
	want := []rootCall{{pool: "local", name: volume, identity: p.To, owner: p.Owner, uid: 65532, gid: 65532, mode: 0o755}}
	if !slices.Equal(created.calls, want) {
		t.Fatalf("provisioning = %+v, want %+v", created.calls, want)
	}

	// An existing volume keeps the identity that created it, and its root is
	// provisioned again with the same owner, which is a no-op for a correct root.
	kept := strings.Repeat("d", 64)
	existing := &rootRecorder{native: n, existing: &api.StorageVolume{Name: volume, Type: "custom", ContentType: "filesystem",
		StorageVolumePut: api.StorageVolumePut{Config: api.ConfigMap{incusapi.BootstrapIdentityKey: kept}}}}
	if err := ensureMetricsVolume(t.Context(), existing, p, reconciler, "exporter"); err != nil {
		t.Fatal(err)
	}
	if len(existing.calls) != 1 || existing.calls[0].identity != kept || existing.calls[0].uid != 65532 ||
		existing.calls[0].gid != 65532 || existing.calls[0].mode != 0o755 {
		t.Fatalf("existing volume provisioned as %+v", existing.calls)
	}
}

func TestMetricsConsumerVolumeRejectsAnUnknownOwner(t *testing.T) {
	p, n := metricsFixture(t, "", "exporter")
	for _, owner := range []struct{ uid, gid string }{{"", "65532"}, {"65532", "x"}, {"0", "65532"}, {"65532", "0"}} {
		reconciler := *n.instances["controller"]
		reconciler.Config = maps.Clone(reconciler.Config)
		reconciler.Config["oci.uid"], reconciler.Config["oci.gid"] = owner.uid, owner.gid
		rec := &rootRecorder{native: n}
		if err := ensureMetricsVolume(t.Context(), rec, p, &reconciler, "exporter"); err == nil || len(rec.calls) != 0 {
			t.Fatalf("owner %v provisioned: %v %+v", owner, err, rec.calls)
		}
	}
}

func TestMetricsConsumerVolumeNeedsTheRootPool(t *testing.T) {
	p, _ := metricsFixture(t, "", "exporter")
	reconciler := &api.Instance{InstancePut: api.InstancePut{Config: api.ConfigMap{"oci.uid": "65532", "oci.gid": "65532"}}}
	rec := &rootRecorder{native: new(fakeNative)}
	if err := ensureMetricsVolume(t.Context(), rec, p, reconciler, "exporter"); err == nil || len(rec.calls) != 0 {
		t.Fatalf("metrics volume provisioned without a root pool: %v", err)
	}
}

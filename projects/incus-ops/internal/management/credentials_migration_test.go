package management

import (
	"maps"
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

// legacyManagementYAML declares the credentials of managementYAML in the
// form that ADR-040 removed: a localFile provider and IncusOps.credentials on
// the same files, as a journal written by an earlier release holds them.
func legacyManagementYAML(t *testing.T, key string) manifest.Set {
	t.Helper()
	doc := managementYAML("bridge", "")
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
	doc = strings.Replace(doc, "  brokerProviders: [broker-files]\n", `  brokerProviders: [broker-files]
  credentials:
    incusClientCertificate: {provider: local-files, key: client.crt}
    incusClientKey: {provider: local-files, key: `+key+`}
`, 1)
	if _, err := manifest.Decode("test", strings.NewReader(doc)); err == nil {
		t.Fatal("Git admission accepted the removed credential form")
	}
	set, err := manifest.DecodeRemovedCredentialForm("test", strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// After a release with ADR-040 took over a revision in the removed form, the
// migrated Git revision that declares the same files with a
// ManagementConfiguration is a handoff on the same image: it changes the
// identity, keeps image and settings, and the worker completes it without
// rebuilding or rewiring the roles.
func TestCredentialMigrationIsASameReleaseHandoff(t *testing.T) {
	previous := legacyManagementYAML(t, "client.key")
	desired := decodeSet(t, managementYAML("bridge", ""))
	transition, err := desired.ManagementTransition(previous)
	if err != nil {
		t.Fatal(err)
	}
	if !transition.CredentialsMigrated || transition.ImageChanged {
		t.Fatalf("unexpected transition %+v", transition)
	}
	for name, to := range transition.To {
		if !to.Equal(transition.From[name]) {
			t.Fatalf("role %s settings changed: %+v", name, to)
		}
	}
	if _, err := previous.ManagementTransition(previous); err == nil {
		t.Fatal("an unchanged revision was a handoff")
	}
	moved := legacyManagementYAML(t, "other.key")
	if _, err := desired.ManagementTransition(moved); err == nil {
		t.Fatal("a migration to different files was a handoff")
	}
	if _, err := desired.ManagementUpgrade(previous); err == nil {
		t.Fatal("a credential migration was an image upgrade")
	}

	ctx := t.Context()
	image := strings.Repeat("c", 64)
	identity, err := desired.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	from, err := previous.ManagementIdentity()
	if err != nil || from == identity {
		t.Fatalf("migration kept the identity: %v", err)
	}
	snapshot, err := manifest.EncodeSnapshot(desired)
	if err != nil {
		t.Fatal(err)
	}
	p := Plan{
		Owner: uuid.New(), Bootstrap: strings.Repeat("a", 40), PreviousCommit: strings.Repeat("b", 40),
		Commit: strings.Repeat("c", 40), From: from, To: identity,
		FromImage: image, ToImage: image, Architecture: "x86_64", Reconciler: "controller", Broker: "secrets",
		Snapshot: snapshot, Phase: staged, IdentityScheme: manifest.ManagementIdentityScheme, CredentialsMigrated: true,
	}
	n := &fakeNative{instances: make(map[string]*api.Instance), rebuilds: make(map[string]int), usable: true, owner: p.Owner}
	devices := make(map[string]api.DevicesMap)
	for _, r := range p.roles() {
		entry := incusapi.BootstrapBinary + " " + r.mode + " run"
		if r.mode == "reconcile" {
			entry += " -management-identity " + p.From + " -credentials-dir /ops-credentials"
		}
		devices[r.name] = api.DevicesMap{
			"eth0":  {"type": "nic", "network": "bridge", "name": "eth0"},
			"state": {"type": "disk", "path": "/ops-state", "source": "ops-" + r.mode, "pool": "local"},
		}
		if r.mode == "reconcile" {
			for _, volume := range []string{"ops-inputs", "ops-broker-inputs"} {
				devices[r.name][volume] = credentialDevice("local", volume)
			}
		}
		live := make(api.DevicesMap)
		for name, device := range devices[r.name] {
			live[name] = maps.Clone(device)
		}
		n.instances[r.name] = &api.Instance{Name: r.name, Type: "container", StatusCode: api.Running, InstancePut: api.InstancePut{
			Architecture: p.Architecture,
			Config: api.ConfigMap{"image.type": "oci", "volatile.base_image": image, "oci.entrypoint": entry,
				"boot.autostart": "true", "boot.autorestart": "true",
				incusapi.BootstrapOwnerKey: p.Owner.String(), incusapi.BootstrapIdentityKey: p.From},
			Devices: live,
		}}
	}
	if p.ReconcilerSpec, err = roleHash(n.instances[p.Reconciler], p, "reconcile"); err != nil {
		t.Fatal(err)
	}
	if p.BrokerSpec, err = roleHash(n.instances[p.Broker], p, "broker"); err != nil {
		t.Fatal(err)
	}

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
	unmarked := p
	unmarked.CredentialsMigrated = false
	if unmarked.valid() {
		t.Fatal("a plan without image, settings or credential change is valid")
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
		if n.rebuilds[r.name] != 0 || live.StatusCode != api.Running || live.Config[incusapi.BootstrapIdentityKey] != p.To ||
			!maps.EqualFunc(live.Devices, devices[r.name], maps.Equal) {
			t.Fatalf("role %s did not keep its layout: %+v", r.name, live.InstancePut)
		}
	}
}

package management

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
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

func TestTCPHandoffWorkerMountsBrokerTrustReadOnly(t *testing.T) {
	p := Plan{Owner: uuid.New(), Architecture: "x86_64", ToImage: strings.Repeat("a", 64)}
	live := &api.Instance{InstancePut: api.InstancePut{
		Config: api.ConfigMap{"oci.entrypoint": incusapi.RuntimeBinary + " reconcile run" +
			" -client-cert /ops-inputs/client.crt -client-key /ops-inputs/client.key" +
			" -server-cert /ops-inputs/server.crt -control-url https://broker.example.test:8443" +
			" -control-tls-cert /ops-broker-tls/client.crt -control-tls-key /ops-broker-tls/client.key" +
			" -control-server-ca /ops-broker-tls/ca.crt"},
		Devices: api.DevicesMap{
			"root":    {"type": "disk", "path": "/", "pool": "local"},
			"eth0":    {"type": "nic", "name": "eth0", "network": "private"},
			"handoff": {"type": "disk", "path": "/ops-handoff", "pool": "local", "source": "handoff"},
			"inputs":  {"type": "disk", "path": "/ops-inputs", "pool": "local", "source": "inputs"},
			"trust":   {"type": "disk", "path": "/ops-broker-tls", "pool": "local", "source": "trust"},
			"control": {"type": "disk", "path": "/ops-broker-control", "pool": "local", "source": "control"},
			"journal": {"type": "disk", "path": "/ops-journal", "pool": "local", "source": "journal"},
		},
	}}
	worker, err := workerPayload(live, p)
	if err != nil {
		t.Fatal(err)
	}
	if worker.Devices["trust"]["readonly"] != "true" || worker.Devices["control"] != nil || worker.Devices["journal"] != nil {
		t.Fatalf("unexpected worker devices: %v", worker.Devices)
	}
	if live.Devices["trust"]["readonly"] != "" || !strings.Contains(worker.Config["oci.entrypoint"], "-control-url") {
		t.Fatal("worker planning changed the live role or dropped the broker endpoint")
	}
	delete(live.Devices, "trust")
	if _, err := workerPayload(live, p); err == nil {
		t.Fatal("TCP handoff admitted without its pinned broker trust")
	}

	live.Config["oci.entrypoint"] = strings.Replace(live.Config["oci.entrypoint"],
		"-control-tls-cert /ops-broker-tls/client.crt -control-tls-key /ops-broker-tls/client.key -control-server-ca /ops-broker-tls/ca.crt",
		"-control-self-signed-key /ops-certs/incus-ops-control/reconciler.key", 1)
	live.Devices["certs"] = map[string]string{"type": "disk", "path": "/ops-certs", "pool": "local", "source": "ops-certs"}
	worker, err = workerPayload(live, p)
	if err != nil {
		t.Fatal(err)
	}
	if device := worker.Devices["certs"]; device["readonly"] != "true" || device["path"] != "/ops-certs/incus-ops-control" ||
		device["source"] != "ops-certs/incus-ops-control" {
		t.Fatalf("worker needs only the pinned control key directory: %v", device)
	}
}

func TestUpgradeResumesWithTheSameVolumes(t *testing.T) {
	ctx := t.Context()
	p := Plan{
		Owner: uuid.New(), Bootstrap: strings.Repeat("a", 40), PreviousCommit: strings.Repeat("b", 40),
		Commit: strings.Repeat("c", 40), From: strings.Repeat("a", 64), To: strings.Repeat("b", 64),
		FromImage: strings.Repeat("c", 64), ToImage: strings.Repeat("d", 64),
		Architecture: "x86_64", Reconciler: "controller", Broker: "secrets", Phase: staged,
	}
	// The desired management declares its credentials in the legacy form on
	// the volume ops-inputs, which the reconciler mounts. The broker's Doppler
	// token is named by the same volume.
	snapshot, err := manifest.EncodeSnapshot(decodeSet(t, managementYAML("bridge", "")))
	if err != nil {
		t.Fatal(err)
	}
	p.Snapshot = snapshot
	const credentials = "ops-inputs"
	n := &fakeNative{instances: make(map[string]*api.Instance), rebuilds: make(map[string]int),
		legacy: map[string][]byte{
			credentials + "/management/client.crt":   []byte("certificate"),
			credentials + "/management/client.key":   []byte("key"),
			"ops-broker-inputs/secrets/broker-token": []byte("doppler"),
		}, published: make(map[string][]byte)}
	for _, r := range p.roles() {
		entry := incusapi.BootstrapBinary + " " + r.mode + " run"
		stateVolume := "ops-broker-state"
		devices := api.DevicesMap{"state": {"type": "disk", "path": "/ops-state", "source": stateVolume, "pool": "local"}}
		if r.mode == "reconcile" {
			entry += " -management-identity " + p.From +
				" -client-cert /ops-credentials/ops-inputs/management/client.crt" +
				" -client-key /ops-credentials/ops-inputs/management/client.key -credentials-dir /ops-credentials"
			devices["state"]["source"] = "ops-journal"
			devices[credentials] = credentialDevice("local", credentials)
			devices["ops-broker-inputs"] = credentialDevice("local", "ops-broker-inputs")
		} else {
			entry += " -bootstrap-identity " + p.From
		}
		n.instances[r.name] = &api.Instance{Name: r.name, Type: "container", StatusCode: api.Running, InstancePut: api.InstancePut{
			Architecture: p.Architecture,
			Config: api.ConfigMap{"image.type": "oci", "volatile.base_image": p.FromImage, "oci.entrypoint": entry,
				"oci.uid": "65532", "oci.gid": "65532",
				incusapi.BootstrapOwnerKey: p.Owner.String(), incusapi.BootstrapIdentityKey: p.From},
			Devices: devices,
		}}
	}
	n.owner = p.Owner
	p.ReconcilerSpec, err = roleHash(n.instances[p.Reconciler], p, "reconcile")
	if err != nil {
		t.Fatal(err)
	}
	p.BrokerSpec, err = roleHash(n.instances[p.Broker], p, "broker")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	root := openTestRoot(t, dir)
	epoch := uuid.New()
	current := policy.Revision{Epoch: epoch, Generation: 7, Hash: strings.Repeat("a", 64)}
	oldSession, newSession := uuid.New(), uuid.New()
	control := new(fakeControlStatus)
	setStatus := func(session uuid.UUID, at time.Time) {
		control.status = &pb.BrokerStatus{Session: session.String(), Accepted: brokercontrol.Revision(current),
			Active: brokercontrol.Revision(current), Ready: true, ObservedAtUnixNano: at.UnixNano()}
	}
	setStatus(oldSession, time.Now())
	if err := policy.WriteFile(root, bootstrap.HandoffFile, marker(p, p.From), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writePlan(root, p); err != nil {
		t.Fatal(err)
	}
	// Reopen the checkpoint before every step, as after a process restart.
	step := func(expected phase, expectedErr bool) Plan {
		t.Helper()
		onDisk, err := ReadPlan(root)
		if err != nil {
			t.Fatal(err)
		}
		w := upgradeWorker{Coordinator: Coordinator{Writer: n}, root: root, rpc: control, epoch: epoch}
		if _, err := w.step(ctx, onDisk); (err != nil) != expectedErr {
			t.Fatalf("step %s: %v", onDisk.Phase, err)
		}
		onDisk, err = ReadPlan(root)
		if err != nil || onDisk.Phase != expected {
			t.Fatalf("phase = %s (%v), want %s", onDisk.Phase, err, expected)
		}
		return onDisk
	}

	step(fenced, false)
	if MayOpenJournal(dir, p.Owner, p.From) == nil || MayOpenJournal(dir, p.Owner, p.To) == nil {
		t.Fatal("fence admitted a journal writer")
	}
	cutover := step(broker, false)
	n.interrupt = true
	step(broker, true) // Native rebuild succeeded but the caller lost the result.
	step(broker, true) // Broker has restarted, but ack is absent.
	if n.rebuilds[p.Broker] != 1 || n.instances[p.Reconciler].StatusCode != api.Stopped {
		t.Fatal("broker rebuild replayed or new writer started without ack")
	}
	setStatus(newSession, cutover.BrokerStopped.Add(-time.Millisecond))
	step(broker, true)
	setStatus(newSession, time.Now())
	step(released, false)
	if MayOpenJournal(dir, p.Owner, p.From) == nil || MayOpenJournal(dir, p.Owner, p.To) != nil {
		t.Fatal("released checkpoint did not exclusively admit the successor")
	}
	step(released, false) // Start.
	step(released, true)  // Running on Incus does not prove journal readiness.
	if err := MarkOnline(root, p); err != nil {
		t.Fatal(err)
	}
	step(complete, false)
	for _, r := range p.roles() {
		live := n.instances[r.name]
		if n.rebuilds[r.name] != 1 || live.Config["volatile.base_image"] != p.ToImage ||
			live.Config[incusapi.BootstrapIdentityKey] != p.To || live.StatusCode != api.Running {
			t.Fatalf("role %s did not converge", r.name)
		}
	}
	// The upgrade moved the credentials into the fixed layout: the reconciler
	// mounts it read-only and names its files; the legacy mount is gone, and
	// the broker mounts none of the layout.
	reconciler, secrets := n.instances[p.Reconciler], n.instances[p.Broker]
	if !maps.Equal(reconciler.Devices[manifest.CredentialsVolume], fixedCredentialDevice("local")) ||
		reconciler.Devices[credentials] != nil ||
		!strings.Contains(reconciler.Config["oci.entrypoint"], " -client-cert /ops-credentials/incus-client.crt ") ||
		!strings.HasSuffix(reconciler.Config["oci.entrypoint"], " -credentials-dir /ops-credentials") {
		t.Fatalf("reconciler did not move to the fixed credentials layout: %v %q", reconciler.Devices, reconciler.Config["oci.entrypoint"])
	}
	if _, mounted := secrets.Devices[manifest.CredentialsVolume]; mounted || strings.Contains(secrets.Config["oci.entrypoint"], "-credentials-dir") {
		t.Fatalf("broker holds credentials: %v", secrets.Devices)
	}
	if !maps.EqualFunc(n.published, map[string][]byte{"incus-client.crt": []byte("certificate"),
		"incus-client.key": []byte("key"), "providers/broker-files": []byte("doppler")}, bytes.Equal) {
		t.Fatalf("credentials layout holds %v", n.published)
	}
	if n.instances[p.Reconciler].Devices["state"]["source"] != "ops-journal" ||
		n.instances[p.Broker].Devices["state"]["source"] != "ops-broker-state" ||
		!strings.Contains(n.instances[p.Broker].Config["oci.entrypoint"], "-bootstrap-identity "+p.From) {
		t.Fatal("handoff replaced persistent state or the broker's state identity")
	}
}

func openTestRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

type fakeNative struct {
	native    //nolint:unused // promotes the methods these tests leave unstubbed
	instances map[string]*api.Instance
	rebuilds  map[string]int
	owner     uuid.UUID
	interrupt bool
	usable    bool
	// markers are the cluster members' enrollment markers; members lists
	// the members of the cluster and pools its pools.
	markers      map[string]uuid.UUID
	members      []string
	pools        []string
	markerWrites int
	// startupErr fails the successor's startup check on a member.
	startupErr error
	startups   []string
	// imported is the fingerprint ImportOCIImage returns.
	imported string
	// legacy holds the files of the legacy volumes, keyed by volume and path,
	// and published the files of the credentials layout.
	legacy    map[string][]byte
	published map[string][]byte
}

// ReadRetainedBootstrapFile reads a file of a legacy volume.
func (n *fakeNative) ReadRetainedBootstrapFile(_ context.Context, _, volume string, _ uuid.UUID, file string, _ int) ([]byte, error) {
	data, ok := n.legacy[volume+file]
	if !ok {
		return nil, api.StatusErrorf(http.StatusNotFound, "not found")
	}
	return bytes.Clone(data), nil
}

// withLegacyCredentials gives a reconciler the credential arguments, mounts and
// files of a deployment that declares its credentials in the legacy form (see
// managementYAML), which is the state a handoff migrates.
func withLegacyCredentials(n *fakeNative, live *api.Instance) {
	live.Config["oci.uid"], live.Config["oci.gid"] = "65532", "65532"
	live.Config["oci.entrypoint"] += " -client-cert /ops-credentials/ops-inputs/management/client.crt" +
		" -client-key /ops-credentials/ops-inputs/management/client.key -credentials-dir /ops-credentials"
	live.Devices["ops-inputs"] = credentialDevice("local", "ops-inputs")
	live.Devices["ops-broker-inputs"] = credentialDevice("local", "ops-broker-inputs")
	n.legacy = map[string][]byte{
		"ops-inputs/management/client.crt":       []byte("certificate"),
		"ops-inputs/management/client.key":       []byte("key"),
		"ops-broker-inputs/secrets/broker-token": []byte("doppler"),
	}
}

// PublishCredentials stores the files of the layout. An existing file with
// other content is a collision.
func (n *fakeNative) PublishCredentials(_ context.Context, _ string, owner uuid.UUID, _ string, _, _ uint32, files []incusapi.CredentialFile) error {
	if owner != n.owner {
		return errors.New("credentials volume owner mismatch")
	}
	if n.published == nil {
		n.published = make(map[string][]byte)
	}
	for _, file := range files {
		if existing, ok := n.published[file.Name]; ok {
			if !bytes.Equal(existing, file.Data) {
				return errors.New("credentials collision")
			}
			continue
		}
		n.published[file.Name] = bytes.Clone(file.Data)
	}
	return nil
}

func (n *fakeNative) GetInstance(_ context.Context, name string) (*api.Instance, string, error) {
	if n.instances[name] == nil {
		return nil, "", api.StatusErrorf(http.StatusNotFound, "not found")
	}
	live := *n.instances[name]
	live.Config = maps.Clone(live.Config)
	return &live, "observed", nil
}

func (n *fakeNative) GetCustomVolume(_ context.Context, _, name string) (*api.StorageVolume, string, error) {
	return &api.StorageVolume{Name: name, Type: "custom", ContentType: "filesystem", StorageVolumePut: api.StorageVolumePut{
		Config: api.ConfigMap{incusapi.BootstrapOwnerKey: n.owner.String(), "security.shifted": "true"},
	}}, "", nil
}

func (*fakeNative) CheckVolumeProject(context.Context) error { return nil }

func (*fakeNative) CheckRebuild(context.Context, string) error { return nil }

func (*fakeNative) LocalOCIImage(context.Context, string, string, bool) error { return nil }

func (*fakeNative) EnsureBootstrapGuestMount(context.Context, string, string) error { return nil }

func (n *fakeNative) ChangePower(_ context.Context, name, action string) (uuid.UUID, error) {
	status := api.Stopped
	if action == "start" {
		status = api.Running
	}
	n.instances[name].StatusCode = status
	return uuid.New(), nil
}

func (n *fakeNative) RebuildInstance(_ context.Context, name, image, _ string) (uuid.UUID, error) {
	n.rebuilds[name]++
	n.instances[name].Config["volatile.base_image"] = image
	if n.interrupt {
		n.interrupt = false
		return uuid.Nil, context.Canceled
	}
	return uuid.New(), nil
}

func (n *fakeNative) UpdateInstance(_ context.Context, name, _ string, put api.InstancePut) (uuid.UUID, error) {
	n.instances[name].InstancePut = put
	return uuid.New(), nil
}

func (*fakeNative) WaitOperation(context.Context, uuid.UUID) (*api.Operation, error) {
	return &api.Operation{StatusCode: api.Success}, nil
}

type fakeControlStatus struct{ status *pb.BrokerStatus }

func (f *fakeControlStatus) GetStatus(context.Context) (*pb.BrokerStatus, error) {
	return f.status, nil
}

func TestRPCUpgradeRequiresFreshSessionAndExactRevision(t *testing.T) {
	epoch, oldSession, newSession := uuid.New(), uuid.New(), uuid.New()
	rev := policy.Revision{Epoch: epoch, Generation: 7, Hash: strings.Repeat("a", 64)}
	now := time.Now()
	p := Plan{Phase: broker, ControlRevision: &rev, ControlSession: &oldSession, BrokerStopped: now.Add(-time.Second)}
	f := &fakeControlStatus{status: &pb.BrokerStatus{Session: oldSession.String(), Accepted: brokercontrol.Revision(rev), Active: brokercontrol.Revision(rev), Ready: true, ObservedAtUnixNano: now.UnixNano()}}
	w := upgradeWorker{rpc: f, epoch: epoch}
	if w.acknowledged(t.Context(), p) {
		t.Fatal("old session passed")
	}
	f.status.Session = newSession.String()
	if !w.acknowledged(t.Context(), p) {
		t.Fatal("new session and exact revision rejected")
	}
	f.status.ObservedAtUnixNano = now.Add(-2 * time.Second).UnixNano()
	if w.acknowledged(t.Context(), p) {
		t.Fatal("pre-stop status passed")
	}
	f.status.ObservedAtUnixNano = now.UnixNano()
	newer := rev
	newer.Generation++
	newer.Hash = strings.Repeat("b", 64)
	f.status.Accepted = brokercontrol.Revision(newer)
	f.status.Active = brokercontrol.Revision(newer)
	if w.acknowledged(t.Context(), p) {
		t.Fatal("unexpected advance before successor")
	}
	p.Phase = released
	if !w.acknowledged(t.Context(), p) {
		t.Fatal("released successor could not advance revision")
	}
}

package management

import (
	"context"
	"encoding/hex"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/brokertest"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type pinnedCutoverFixture struct {
	*fakeNative
	probe incusapi.BrokerControlTCPProbe
}

func (n pinnedCutoverFixture) ObservePinnedBrokerControl(_ context.Context, instance, iface, pool, keyPath string, scope brokercontrol.Scope) (incusapi.BrokerControlTCPProbe, error) {
	if instance != "broker" || iface != incusapi.BrokerControlInterface || pool != "local" ||
		scope.Deployment != n.probe.Deployment || scope.Member != n.probe.Member {
		return incusapi.BrokerControlTCPProbe{}, incusapi.ErrBootstrapResource
	}
	probe := n.probe
	probe.KeyPath = keyPath
	return probe, nil
}

type cutoverStatusHandler struct {
	controlpbconnect.UnimplementedBrokerControlHandler
	hub *brokercontrol.StatusHub
}

func (h cutoverStatusHandler) GetStatus(ctx context.Context, req *pb.StatusRequest) (*pb.BrokerStatus, error) {
	return h.hub.GetStatus(ctx, req)
}

func TestLegacyBrokerHandoffRequiresPinnedPolicyBeforeReleasingWriter(t *testing.T) {
	ctx := t.Context()
	p := Plan{
		Owner: uuid.New(), Bootstrap: strings.Repeat("a", 40), PreviousCommit: strings.Repeat("b", 40),
		Commit: strings.Repeat("c", 40), From: strings.Repeat("a", 64), To: strings.Repeat("b", 64),
		FromImage: strings.Repeat("c", 64), ToImage: strings.Repeat("d", 64),
		Architecture: "x86_64", Reconciler: "controller", Broker: "broker", Phase: broker,
		BrokerStopped: time.Now().Add(-time.Second),
	}
	var err error
	p.Snapshot, err = manifest.EncodeSnapshot(decodeSet(t, managementYAML("bridge", "")))
	if err != nil {
		t.Fatal(err)
	}
	revision := policy.Revision{Epoch: uuid.New(), Generation: 7, Hash: strings.Repeat("e", 64)}
	oldSession, newSession := uuid.New(), uuid.New()
	p.ControlRevision, p.ControlSession = &revision, &oldSession
	p.ControlCutover = &ControlCutover{Pool: "local", Member: p.Owner, ReconcilerExport: 5, BrokerExport: 5}
	n := &fakeNative{owner: p.Owner, instances: make(map[string]*api.Instance), rebuilds: make(map[string]int)}
	for _, r := range p.roles() {
		identity := "-bootstrap-identity"
		if r.mode == "reconcile" {
			identity = "-management-identity"
		}
		n.instances[r.name] = &api.Instance{Name: r.name, Type: "container", StatusCode: api.Stopped, InstancePut: api.InstancePut{
			Architecture: p.Architecture,
			Config: api.ConfigMap{"image.type": "oci", "volatile.base_image": p.FromImage,
				"oci.entrypoint":           incusapi.BootstrapBinary + " " + r.mode + " run -control-dir " + legacyControlMount + " " + legacyExportFlag + " " + legacyExportMount + " " + identity + " " + p.From,
				incusapi.BootstrapOwnerKey: p.Owner.String(), incusapi.BootstrapIdentityKey: p.From},
			Devices: api.DevicesMap{
				legacyControlVolume: controlDisk("local", legacyControlVolume, legacyControlMount, r.mode == "reconcile"),
				legacyExportVolume:  controlDisk("local", legacyExportVolume, legacyExportMount, r.mode == "broker"),
			},
		}}
	}
	withLegacyCredentials(n, n.instances[p.Reconciler])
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
	w := upgradeWorker{Coordinator: Coordinator{Dir: dir}, root: root, epoch: revision.Epoch}
	clientIdentity, err := w.cutoverIdentity(p.Owner)
	if err != nil {
		t.Fatal(err)
	}
	scope := brokercontrol.Scope{Deployment: p.Owner, Member: p.ControlCutover.Member}
	brokerID, reconcilerID := brokercontrol.BrokerIdentity(scope.Deployment, scope.Member), brokercontrol.ReconcilerIdentity(p.Owner)
	serverKey, err := brokercontrol.LoadOrCreateControlKey(dir + "/broker.key")
	if err != nil {
		t.Fatal(err)
	}
	serverIdentity, _, err := brokercontrol.SelfSignedIdentity(brokerID, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := brokercontrol.NewPinnedPeerTrust(brokerID, reconcilerID, serverIdentity,
		[]brokercontrol.PeerPin{brokercontrol.PinOf(clientIdentity.Certificate[0])})
	if err != nil {
		t.Fatal(err)
	}
	hub := brokercontrol.NewScopedStatusHub(oldSession, scope)
	handler := cutoverStatusHandler{hub: hub}
	server := httptest.NewUnstartedServer(brokercontrol.TCPHandlerWithTrust(handler, trust))
	server.TLS, err = brokercontrol.TCPTLSConfigWithTrust(trust)
	if err != nil {
		t.Fatal(err)
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	pin := brokercontrol.PinOf(serverIdentity.Certificate[0])
	w.Writer = pinnedCutoverFixture{fakeNative: n, probe: incusapi.BrokerControlTCPProbe{
		URL: server.URL, Deployment: p.Owner, Member: scope.Member, BrokerPins: []string{hex.EncodeToString(pin[:])}, SelfSigned: true,
	}}
	publish := func(session uuid.UUID, rev policy.Revision) {
		now := time.Now()
		hub.Publish(session, rev, policy.Ack{Version: policy.Version, Revision: rev, Ready: []string{}, RefreshedAt: now},
			policy.RefreshReport{}, nil, now)
	}
	publish(oldSession, revision)
	if _, err := w.step(ctx, p); err == nil || n.instances[p.Reconciler].StatusCode != api.Stopped {
		t.Fatal("the old broker session released the successor")
	}
	if live := n.instances[p.Broker]; live.Devices[legacyControlVolume] != nil ||
		live.Devices[incusapi.BrokerExchangeVolume]["path"] != incusapi.BrokerExchangeMount ||
		!strings.Contains(live.Config["oci.entrypoint"], "-control-self-signed-key /ops-state/private/broker-control.pem") {
		t.Fatal("the broker did not switch its management volume")
	}
	future := revision
	future.Generation++
	publish(newSession, future)
	if _, err := w.step(ctx, p); err == nil {
		t.Fatal("a newer policy released the successor before the fenced policy was proven")
	}
	publish(newSession, revision)
	if phase, err := w.step(ctx, p); err != nil || phase != released {
		t.Fatalf("the authenticated, exact policy did not release the successor: %s, %v", phase, err)
	}
	for _, role := range n.instances {
		if role.Devices[legacyExportVolume] != nil || strings.Contains(role.Config["oci.entrypoint"], legacyExportFlag) {
			t.Fatal("the cutover retained a certificate export mount or flag")
		}
	}
	if n.rebuilds[p.Broker] != 1 || n.instances[p.Reconciler].Devices[legacyControlVolume] != nil ||
		!strings.Contains(n.instances[p.Reconciler].Config["oci.entrypoint"], "-control-broker "+p.Broker) {
		t.Fatal("the resumed cutover rebuilt the broker again or left legacy reconciler control")
	}
	// The successor rotates away the temporary worker pin as it starts.
	// Reopening the released checkpoint cannot depend on the old identity.
	if err := trust.UpdatePins(nil); err != nil {
		t.Fatal(err)
	}
	onDisk, err := ReadPlan(root)
	if err != nil {
		t.Fatal(err)
	}
	if phase, err := w.step(ctx, onDisk); err != nil || phase != released {
		t.Fatalf("the successor did not start after the temporary pin was revoked: %s, %v", phase, err)
	}
	if _, err := w.step(ctx, onDisk); err == nil {
		t.Fatal("the worker completed before the successor acknowledged ownership")
	}
	if err := MarkOnline(root, onDisk); err != nil {
		t.Fatal(err)
	}
	if phase, err := w.step(ctx, onDisk); err != nil || phase != complete {
		t.Fatalf("the successor proved ownership but handoff did not complete: %s, %v", phase, err)
	}

}

func TestWorkerRediscoversPinnedBrokerAfterItsEndpointMoves(t *testing.T) {
	scope := brokercontrol.Scope{Deployment: uuid.New(), Member: uuid.New()}
	serverTrust, clientTrust := brokertest.PinnedTrust(t, scope)
	start := func(session uuid.UUID) *httptest.Server {
		t.Helper()
		hub := brokercontrol.NewScopedStatusHub(session, scope)
		server := httptest.NewUnstartedServer(brokercontrol.TCPHandlerWithTrust(cutoverStatusHandler{hub: hub}, serverTrust))
		var err error
		server.TLS, err = brokercontrol.TCPTLSConfigWithTrust(serverTrust)
		if err != nil {
			t.Fatal(err)
		}
		server.StartTLS()
		t.Cleanup(server.Close)
		return server
	}
	before, after := uuid.New(), uuid.New()
	original := start(before)
	address, discoveries := original.URL, 0
	worker := workerControl{open: func(context.Context) (*brokercontrol.Client, error) {
		discoveries++
		return brokercontrol.NewTCPClientWithTrust(address, clientTrust)
	}}
	t.Cleanup(worker.Close)
	assertSession := func(session uuid.UUID) {
		t.Helper()
		status, err := worker.GetStatus(t.Context())
		if err != nil || status.GetSession() != session.String() {
			t.Fatalf("worker did not observe broker session %s: %v", session, err)
		}
	}
	assertSession(before)
	assertSession(before)
	replacement := start(after)
	original.Close()
	address = replacement.URL
	if _, err := worker.GetStatus(t.Context()); err == nil {
		t.Fatal("the old listener still returned broker status")
	}
	assertSession(after)
	if discoveries != 2 {
		t.Fatalf("broker endpoint discoveries = %d, want 2", discoveries)
	}
}

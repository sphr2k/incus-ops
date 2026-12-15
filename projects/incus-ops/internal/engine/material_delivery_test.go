package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// materialBroker stands in for a broker that holds only pushed material.
type materialBroker struct {
	controlpbconnect.UnimplementedBrokerControlHandler
	mu       sync.Mutex
	hub      *brokercontrol.StatusHub
	session  uuid.UUID
	revision policy.Revision
	bindings []string
	resident map[string]brokercontrol.MaterialReadiness
	pushes   []*pb.PushMaterialRequest
	reject   bool
	now      func() time.Time
}

// publish reports the broker's current state; the lock must be held.
func (b *materialBroker) publish() {
	now := time.Now()
	if b.now != nil {
		now = b.now()
	}
	b.hub.PublishWithMaterial(b.session, b.revision,
		policy.Ack{Version: policy.Version, Revision: b.revision, Ready: b.bindings, RefreshedAt: now},
		policy.RefreshReport{Revision: b.revision, Session: b.session, RefreshedAt: now}, nil, b.resident, now)
}

// restart gives the broker a new session with no resident material.
func (b *materialBroker) restart() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.session = uuid.New()
	b.hub = brokercontrol.NewStatusHub(b.session)
	b.resident = map[string]brokercontrol.MaterialReadiness{}
	b.publish()
}

func (b *materialBroker) GetStatus(ctx context.Context, req *pb.StatusRequest) (*pb.BrokerStatus, error) {
	b.mu.Lock()
	hub := b.hub
	b.mu.Unlock()
	return hub.GetStatus(ctx, req)
}

func (b *materialBroker) PushMaterial(_ context.Context, req *pb.PushMaterialRequest) (*pb.PushMaterialReceipt, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reject || req.GetSession() != b.session.String() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "synthetic rejection")
	}
	// Like the broker, keep the resident revision for the whole session and
	// refuse anything that is not newer.
	if held, ok := b.resident[req.GetBinding()]; ok && held.Incarnation.String() == req.GetIncarnation() &&
		req.GetMaterialRevision() <= held.MaterialRevision {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "stale material revision")
	}
	b.pushes = append(b.pushes, req)
	incarnation, _ := uuid.Parse(req.GetIncarnation())
	b.resident[req.GetBinding()] = brokercontrol.MaterialReadiness{
		Incarnation: incarnation, MaterialRevision: req.GetMaterialRevision(), MaterialGeneration: req.GetMaterialGeneration(),
		IssuedAt: time.Unix(0, req.GetIssuedAtUnixNano()), FreshUntil: time.Unix(0, req.GetFreshUntilUnixNano()), Ready: true,
	}
	b.publish()
	return &pb.PushMaterialReceipt{Revision: req.GetRevision(), Session: req.GetSession(), Binding: req.GetBinding(),
		MaterialGeneration: req.GetMaterialGeneration(), Accepted: true, Incarnation: req.GetIncarnation(),
		MaterialRevision: req.GetMaterialRevision()}, nil
}

// refresh republishes the status, as the broker does continuously.
func (b *materialBroker) refresh() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.publish()
}

func (b *materialBroker) pushed() []*pb.PushMaterialRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]*pb.PushMaterialRequest(nil), b.pushes...)
}

// The reconciler resolves each acknowledged binding from its own credentials
// and pushes the result; a start is fenced on the broker holding exactly the
// issued generation. Nothing is pushed again while that generation is
// resident and not due, and a provider denial fences only its own binding.
func TestReconcilerDeliversMaterialAndFencesStartsOnIt(t *testing.T) {
	ctx := t.Context()
	credentials := t.TempDir()
	// The Doppler service token of the provider, in the fixed credentials layout.
	tokenDir := filepath.Join(credentials, "providers")
	if err := os.MkdirAll(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokenDir, "workload"), []byte("dp.st.synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The Doppler config holds the values; a key removed from it is missing.
	values := map[string]string{}
	write := func(key, value string) {
		values[key] = value
	}
	write("DB_PASS", "db-secret-1")
	write("API_KEY", "api-secret-1")

	clock := time.Now()
	reader := material.DopplerReaderFunc(func(_ context.Context, _, _, _ string, keys []string) (map[string]string, error) {
		out := make(map[string]string, len(keys))
		for _, key := range keys {
			value, ok := values[key]
			if !ok {
				return nil, material.ErrSourceMissing
			}
			out[key] = value
		}
		return out, nil
	})
	authority, err := material.NewAuthority(material.Config{CredentialsDir: credentials, Now: func() time.Time { return clock }, Doppler: reader})
	if err != nil {
		t.Fatal(err)
	}
	delivery := newMaterialDelivery(authority)
	delivery.now = func() time.Time { return clock }

	source := policy.ProviderSource{Doppler: &policy.DopplerSource{Project: "example", Config: "app", Provider: "workload"}}
	binding := func(id, key string) policy.Binding {
		projection := policy.Projection{Source: source, Key: key}
		return policy.Binding{ID: id, ResourceID: uuid.New(), Project: "example", Instance: strings.ToLower(key),
			Env: map[string]string{"VALUE": projection.Selector()}, Outputs: map[string]policy.Projection{projection.Selector(): projection},
			RefreshInterval: 10 * time.Minute}
	}
	db, api := binding("b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "DB_PASS"), binding("b-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "API_KEY")
	revision := policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("a", 64)}
	broker := &materialBroker{revision: revision, bindings: []string{db.ID, api.ID}, now: func() time.Time { return clock }}
	broker.restart()
	advance := func(by time.Duration) {
		clock = clock.Add(by)
		broker.refresh()
	}
	client := startTestBrokerControl(t, testControlDir(t), broker)
	deliver := func(bindings ...policy.Binding) string {
		t.Helper()
		_, reason := delivery.deliver(ctx, client, material.ProtectedIndex{}, revision, bindings)
		return reason
	}

	if err := delivery.confirm(ctx, client, revision, db); err == nil {
		t.Fatal("a start was admitted before any material was delivered")
	}
	if reason := deliver(db, api); reason != materialDelivered {
		t.Fatalf("first delivery: %s", reason)
	}
	first := broker.pushed()
	if len(first) != 2 {
		t.Fatalf("first delivery pushed %d bundles", len(first))
	}
	byBinding := map[string]*pb.PushMaterialRequest{first[0].GetBinding(): first[0], first[1].GetBinding(): first[1]}
	if byBinding[db.ID].GetEnv()["VALUE"] != "db-secret-1" || byBinding[api.ID].GetEnv()["VALUE"] != "api-secret-1" ||
		byBinding[db.ID].GetIncarnation() != db.ResourceID.String() {
		t.Fatal("pushed material does not match the bindings")
	}
	for _, b := range []policy.Binding{db, api} {
		if err := delivery.confirm(ctx, client, revision, b); err != nil {
			t.Fatalf("delivered material did not admit a start: %v", err)
		}
	}
	// Another incarnation of the same binding is not covered.
	recreated := db
	recreated.ResourceID = uuid.New()
	if err := delivery.confirm(ctx, client, revision, recreated); err == nil {
		t.Fatal("material of a previous incarnation admitted a start")
	}

	// Resident and not due: nothing is resolved or pushed again.
	if reason := deliver(db, api); reason != materialDelivered || len(broker.pushed()) != 2 {
		t.Fatalf("idle round pushed again: %s, %d pushes", reason, len(broker.pushed()))
	}

	// At half of the freshness window the generation is renewed, and a
	// rotated value travels with it.
	write("DB_PASS", "db-secret-2")
	advance(6 * time.Minute)
	if reason := deliver(db, api); reason != materialDelivered {
		t.Fatalf("renewal: %s", reason)
	}
	renewed := broker.pushed()
	if len(renewed) != 4 {
		t.Fatalf("renewal pushed %d bundles in total, want 4", len(renewed))
	}
	for _, push := range renewed[2:] {
		if push.GetBinding() == db.ID && (push.GetEnv()["VALUE"] != "db-secret-2" || push.GetMaterialGeneration() == byBinding[db.ID].GetMaterialGeneration()) {
			t.Fatal("renewal did not deliver the rotated value under a new generation")
		}
	}

	// A broker restart loses resident material; the next round delivers it
	// to the new session, and starts stay fenced until then.
	broker.restart()
	if err := delivery.confirm(ctx, client, revision, db); err == nil {
		t.Fatal("material of a previous broker session admitted a start")
	}
	if reason := deliver(db, api); reason != materialDelivered || len(broker.pushed()) != 6 {
		t.Fatalf("redelivery after broker restart: %s, %d pushes", reason, len(broker.pushed()))
	}
	if err := delivery.confirm(ctx, client, revision, db); err != nil {
		t.Fatalf("redelivered material did not admit a start: %v", err)
	}

	// A missing source fences its own binding and leaves the other alone.
	delete(values, "API_KEY")
	advance(6 * time.Minute)
	if reason := deliver(db, api); reason != materialDenied {
		t.Fatalf("missing source: %s", reason)
	}
	if err := delivery.confirm(ctx, client, revision, api); err == nil {
		t.Fatal("a binding whose source is gone still admits a start")
	}
	if err := delivery.confirm(ctx, client, revision, db); err != nil {
		t.Fatalf("an unrelated binding lost its material: %v", err)
	}

	// A push the broker refuses is reported and admits nothing.
	write("API_KEY", "api-secret-3")
	advance(deliveryRetryBase)
	broker.mu.Lock()
	broker.reject = true
	broker.mu.Unlock()
	if reason := deliver(db, api); reason != materialPushBlocked {
		t.Fatalf("refused push: %s", reason)
	}
	if err := delivery.confirm(ctx, client, revision, api); err == nil {
		t.Fatal("a refused push admitted a start")
	}

	// The refused binding is held off, not retried every round.
	broker.mu.Lock()
	broker.reject = false
	broker.mu.Unlock()
	before := len(broker.pushed())
	if reason := deliver(db, api); reason != materialPushBlocked || len(broker.pushed()) != before {
		t.Fatalf("a failed delivery was retried immediately: %s, %d new pushes", reason, len(broker.pushed())-before)
	}
	advance(2 * deliveryRetryBase)
	if reason := deliver(db, api); reason != materialDelivered {
		t.Fatalf("delivery after the retry delay: %s", reason)
	}
	if err := delivery.confirm(ctx, client, revision, api); err != nil {
		t.Fatalf("recovered binding does not admit a start: %v", err)
	}

	// A restarted reconciler has lost its counters. It continues above the
	// revision the broker still holds for this session and is not refused.
	restartedAuthority, err := material.NewAuthority(material.Config{CredentialsDir: credentials, Now: func() time.Time { return clock }, Doppler: reader})
	if err != nil {
		t.Fatal(err)
	}
	restarted := newMaterialDelivery(restartedAuthority)
	restarted.now = func() time.Time { return clock }
	if err := restarted.confirm(ctx, client, revision, db); err == nil {
		t.Fatal("a restarted reconciler admitted a start before delivering")
	}
	if _, reason := restarted.deliver(ctx, client, material.ProtectedIndex{}, revision, []policy.Binding{db, api}); reason != materialDelivered {
		t.Fatalf("delivery by a restarted reconciler: %s", reason)
	}
	if err := restarted.confirm(ctx, client, revision, db); err != nil {
		t.Fatalf("restarted reconciler does not admit a start after delivering: %v", err)
	}

	// While a newer policy is held back, the material of the last delivered
	// one is still renewed.
	advance(6 * time.Minute)
	before = len(broker.pushed())
	if _, reason := restarted.renew(ctx, client); reason != materialDelivered || len(broker.pushed()) != before+2 {
		t.Fatalf("renewal without a newer acknowledged policy: %s, %d new pushes", reason, len(broker.pushed())-before)
	}

	// A binding that left the policy is forgotten.
	if reason := deliver(api); reason != materialDelivered {
		t.Fatalf("delivery after the policy shrank: %s", reason)
	}
	if err := delivery.confirm(ctx, client, revision, db); err == nil {
		t.Fatal("a binding outside the policy still admits a start")
	}
}

// A workload may never project a protected management credential, whatever
// the policy says.
func TestProtectedSourceIsNeverDelivered(t *testing.T) {
	ctx := t.Context()
	credentials := t.TempDir()
	dir := filepath.Join(credentials, "ops-management", "git")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("management-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	authority, err := material.NewAuthority(material.Config{CredentialsDir: credentials})
	if err != nil {
		t.Fatal(err)
	}
	delivery := newMaterialDelivery(authority)
	projection := policy.Projection{Source: policy.ProviderSource{LocalFile: &policy.LocalSource{Volume: "ops-management", Directory: "git"}}, Key: "token"}
	binding := policy.Binding{ID: "b-cccccccccccccccccccccccccccccccc", ResourceID: uuid.New(),
		Env: map[string]string{"VALUE": projection.Selector()}, Outputs: map[string]policy.Projection{projection.Selector(): projection}}
	revision := policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("a", 64)}
	broker := &materialBroker{revision: revision, bindings: []string{binding.ID}}
	broker.restart()
	client := startTestBrokerControl(t, testControlDir(t), broker)

	set := protectedGitTokenSet(t)
	if _, reason := delivery.deliver(ctx, client, material.BuildProtectedIndex(set), revision, []policy.Binding{binding}); reason != materialDenied {
		t.Fatalf("protected source: %s", reason)
	}
	if len(broker.pushed()) != 0 {
		t.Fatal("a protected credential was pushed to the broker")
	}
}

// protectedGitTokenSet declares a management Git token on a local provider.
func protectedGitTokenSet(t *testing.T) manifest.Set {
	t.Helper()
	return manifest.Set{
		Providers: []manifest.SecretProvider{{
			Metadata: manifest.Metadata{Name: "management"},
			Spec:     manifest.SecretProviderSpec{Type: "localFile", LocalFile: &manifest.LocalFileSpec{Volume: "ops-management", Directory: "git"}},
		}},
		IncusOps: &manifest.IncusOps{Spec: manifest.IncusOpsSpec{Credentials: &manifest.ManagementCredentials{
			GitToken: &manifest.DirectSecretRef{Provider: "management", Key: "token"},
		}}},
	}
}

// A renewal reads the provider again even when the provider's own maximum
// age would still allow the cached snapshot; otherwise material would expire
// before any outage could be noticed.
func TestRenewalReadsTheProviderAgain(t *testing.T) {
	ctx := t.Context()
	const token = "dp.st.fixture." + "0123456789abcdefghijABCDEFGHIJ0123456789ab"
	credentials := t.TempDir()
	tokenDir := filepath.Join(credentials, "providers")
	if err := os.MkdirAll(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokenDir, "doppler"), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := time.Now()
	reads, value := 0, "secret-1"
	authority, err := material.NewAuthority(material.Config{CredentialsDir: credentials, Now: func() time.Time { return clock },
		Doppler: material.DopplerReaderFunc(func(_ context.Context, _, _, got string, keys []string) (map[string]string, error) {
			if got != token {
				t.Errorf("provider read used an unexpected token")
			}
			reads++
			out := map[string]string{}
			for _, key := range keys {
				out[key] = value
			}
			return out, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	delivery := newMaterialDelivery(authority)
	delivery.now = func() time.Time { return clock }
	projection := policy.Projection{Key: "APP_KEY", Source: policy.ProviderSource{Doppler: &policy.DopplerSource{
		Project: "fixture", Config: "test", Provider: "doppler", MaxAge: 10 * time.Minute,
	}}}
	binding := policy.Binding{ID: "b-dddddddddddddddddddddddddddddddd", ResourceID: uuid.New(),
		Env: map[string]string{"VALUE": projection.Selector()}, Outputs: map[string]policy.Projection{projection.Selector(): projection},
		RefreshInterval: 10 * time.Minute}
	revision := policy.Revision{Epoch: uuid.New(), Generation: 1, Hash: strings.Repeat("a", 64)}
	broker := &materialBroker{revision: revision, bindings: []string{binding.ID}, now: func() time.Time { return clock }}
	broker.restart()
	client := startTestBrokerControl(t, testControlDir(t), broker)
	deliver := func() string {
		_, reason := delivery.deliver(ctx, client, material.ProtectedIndex{}, revision, []policy.Binding{binding})
		return reason
	}

	if reason := deliver(); reason != materialDelivered || reads != 1 {
		t.Fatalf("first delivery: %s after %d provider reads", reason, reads)
	}
	if reason := deliver(); reason != materialDelivered || reads != 1 || len(broker.pushed()) != 1 {
		t.Fatalf("idle round: %s, %d reads, %d pushes", reason, reads, len(broker.pushed()))
	}
	value = "secret-2"
	clock = clock.Add(6 * time.Minute)
	broker.refresh()
	if reason := deliver(); reason != materialDelivered || reads != 2 {
		t.Fatalf("renewal within the provider's maximum age: %s after %d provider reads, want 2", reason, reads)
	}
	pushes := broker.pushed()
	if len(pushes) != 2 || pushes[1].GetEnv()["VALUE"] != "secret-2" {
		t.Fatalf("renewal did not deliver the current value in one push: %d pushes", len(pushes))
	}
	if reason := deliver(); reason != materialDelivered || reads != 2 || len(broker.pushed()) != 2 {
		t.Fatalf("round after the renewal: %s, %d reads, %d pushes", reason, reads, len(broker.pushed()))
	}
}

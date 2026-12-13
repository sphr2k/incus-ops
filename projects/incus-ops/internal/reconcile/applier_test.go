package reconcile

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const project = "native-test"
const name = "test-workload"
const pool = "test-pool"
const volumeName = "persistent-data"
const volumePath = "/1.0/storage-pools/" + pool + "/volumes/custom"

var instanceKey = manifest.Identity{Kind: manifest.InstanceKind, Project: project, Name: name}
var volumeKey = manifest.Identity{Kind: manifest.StorageVolumeKind, Project: project, Pool: pool, Name: volumeName}

type fixture struct {
	t               *testing.T
	mu              sync.Mutex
	workload        *api.Instance
	volume          *api.StorageVolume
	operations      map[string]bool
	etag            int
	volumeETag      int
	changeCount     int
	rejectUpdate    bool
	loseResponse    bool
	inherited       bool
	projectImages   string
	createdFrom     api.InstanceSource
	projectReads    int
	failProjectRead int
	beforeMutation  func(*http.Request)
	afterPower      func(*http.Request)
	extraRoute      func(http.ResponseWriter, *http.Request) bool
	intercept       func(http.ResponseWriter, *http.Request) bool
}

func (f *fixture) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("project") != project || r.Header.Get("X-Incus-authenticated") != "true" || len(r.TLS.PeerCertificates) != 1 {
		f.t.Error("unscoped or unauthenticated native request")
		replyError(w, http.StatusForbidden)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != http.MethodGet && r.URL.Path != "/1.0/images" && f.beforeMutation != nil {
		f.beforeMutation(r)
	}
	if f.intercept != nil && f.intercept(w, r) {
		return
	}
	switch r.URL.Path {
	case "/1.0":
		reply(w, http.StatusOK, map[string]any{
			"auth":           "trusted",
			"api_extensions": []string{"projects", "storage", "instances", "instances_rebuild", "container_exec_user_group_cwd", "container_backup"},
			"environment":    map[string]any{"architectures": []string{"x86_64"}},
		})
	case "/1.0/projects/" + project:
		f.projectReads++
		if f.projectReads == f.failProjectRead {
			replyError(w, http.StatusServiceUnavailable)
			return
		}
		reply(w, http.StatusOK, map[string]any{"name": project, "config": map[string]string{
			"features.storage.volumes": fmt.Sprint(!f.inherited), "features.images": f.projectImages,
		}})
	case "/1.0/instances":
		if r.Method == http.MethodGet {
			items := []api.Instance{}
			if f.workload != nil {
				items = append(items, *f.workload)
			}
			reply(w, http.StatusOK, items)
			return
		}
		payload := decode[api.InstancesPost](f.t, r)
		wantMode := ""
		if payload.Source.Protocol == "oci" {
			wantMode = "pull"
		}
		if r.Method != http.MethodPost || payload.Name != name || payload.Start || payload.Source.Mode != wantMode {
			f.t.Errorf("unexpected instance create request: %s", r.Method)
			replyError(w, http.StatusBadRequest)
			return
		}
		if f.workload != nil {
			replyError(w, http.StatusConflict)
			return
		}
		f.createdFrom = payload.Source
		f.workload = &api.Instance{InstancePut: payload.InstancePut, Name: name, Project: project,
			Type: string(payload.Type), StatusCode: api.Stopped}
		if payload.Type == api.InstanceTypeVM && payload.Source.Fingerprint != "" {
			f.workload.Config["volatile.base_image"] = payload.Source.Fingerprint
		}
		if f.projectImages != "" && payload.Type == api.InstanceTypeContainer && payload.Source.Fingerprint != "" {
			f.workload.Config["volatile.base_image"] = payload.Source.Fingerprint
			f.workload.Config["image.type"] = "oci"
			f.workload.ExpandedConfig = f.workload.Config
		}
		f.etag++
		f.changeCount++
		f.accept(w)
	case "/1.0/instances/" + name:
		if f.workload == nil {
			replyError(w, http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("ETag", f.instanceTag())
			reply(w, http.StatusOK, f.workload)
		case http.MethodPut:
			if r.Header.Get("If-Match") != f.instanceTag() {
				f.t.Error("update lacked the latest instance ETag")
				replyError(w, http.StatusPreconditionFailed)
				return
			}
			if f.rejectUpdate {
				f.rejectUpdate = false
				f.workload.Config["user.foreign"] = "changed-before-retry"
				f.etag++
				replyError(w, http.StatusPreconditionFailed)
				return
			}
			f.workload.InstancePut = decode[api.InstancePut](f.t, r)
			if f.workload.Config["image.type"] == "oci" {
				f.workload.ExpandedConfig = f.workload.Config
			}
			f.etag++
			f.changeCount++
			f.accept(w)
		default:
			f.t.Errorf("unexpected mutation %s", r.Method)
			replyError(w, http.StatusBadRequest)
		}
	case "/1.0/instances/" + name + "/state":
		payload := decode[api.InstanceStatePut](f.t, r)
		if r.Method != http.MethodPut || payload.Force || (payload.Action != "start" && payload.Action != "stop") {
			f.t.Errorf("unexpected power request: %s", r.Method)
			replyError(w, http.StatusBadRequest)
			return
		}
		f.workload.StatusCode = api.Stopped
		if payload.Action == "start" {
			f.workload.StatusCode = api.Running
		}
		f.changeCount++
		if f.afterPower != nil {
			f.afterPower(r)
		}
		f.accept(w)
	case volumePath:
		if r.Method == http.MethodGet {
			items := []api.StorageVolume{}
			if f.volume != nil {
				items = append(items, *f.volume)
			}
			reply(w, http.StatusOK, items)
			return
		}
		payload := decode[api.StorageVolumesPost](f.t, r)
		if r.Method != http.MethodPost || payload.Name != volumeName || payload.Type != "custom" {
			f.t.Errorf("unexpected volume create request: %s", r.Method)
			replyError(w, http.StatusBadRequest)
			return
		}
		if f.volume != nil {
			replyError(w, http.StatusConflict)
			return
		}
		f.volume = &api.StorageVolume{StorageVolumePut: payload.StorageVolumePut, Name: payload.Name,
			Type: "custom", ContentType: payload.ContentType, Project: project, CreatedAt: time.Now().UTC()}
		f.volumeETag++
		f.changeCount++
		reply(w, http.StatusOK, nil)
	case volumePath + "/" + volumeName:
		if f.volume == nil {
			replyError(w, http.StatusNotFound)
			return
		}
		etag := fmt.Sprintf(`"volume-%d"`, f.volumeETag)
		if r.Method == http.MethodGet {
			w.Header().Set("ETag", etag)
			reply(w, http.StatusOK, f.volume)
			return
		}
		if r.Method != http.MethodPut || r.Header.Get("If-Match") != etag {
			f.t.Errorf("invalid volume mutation: %s", r.Method)
			replyError(w, http.StatusBadRequest)
			return
		}
		f.volume.StorageVolumePut = decode[api.StorageVolumePut](f.t, r)
		f.volumeETag++
		f.changeCount++
		reply(w, http.StatusOK, nil)
	default:
		if f.extraRoute != nil && f.extraRoute(w, r) {
			return
		}
		if id, ok := strings.CutPrefix(r.URL.Path, "/1.0/operations/"); ok && f.operations[id] {
			reply(w, http.StatusOK, api.Operation{ID: id, StatusCode: api.Success})
			return
		}
		f.t.Errorf("unexpected native route %s %s", r.Method, r.URL.Path)
		replyError(w, http.StatusNotFound)
	}
}

func (f *fixture) instanceTag() string {
	return fmt.Sprintf(`"instance-%d"`, f.etag)
}

func (f *fixture) accept(w http.ResponseWriter) {
	if f.loseResponse {
		f.loseResponse = false
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			f.t.Errorf("simulate disconnect: %v", err)
			return
		}
		_ = conn.Close()
		return
	}
	id := uuid.NewString()
	f.operations[id] = true
	reply(w, http.StatusAccepted, api.Operation{ID: id, StatusCode: api.Running})
}

func reply(w http.ResponseWriter, code int, metadata any) {
	kind := "sync"
	if code == http.StatusAccepted {
		kind = "async"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": kind, "metadata": metadata})
}

func replyError(w http.ResponseWriter, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error_code": code, "error": http.StatusText(code)})
}

func decode[T any](t *testing.T, r *http.Request) T {
	t.Helper()
	var value T
	if err := json.NewDecoder(r.Body).Decode(&value); err != nil {
		t.Errorf("decode test request: %v", err)
	}
	return value
}

func (f *fixture) change(edit func(*fixture)) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	edit(f)
}

func testNativeConfig(t *testing.T) (*fixture, incusapi.Config) {
	t.Helper()
	f := &fixture{t: t, operations: make(map[string]bool)}
	server := httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	server.StartTLS()
	t.Cleanup(server.Close)
	cert := server.TLS.Certificates[0]
	keyDER, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return f, incusapi.Config{Endpoint: server.URL, Project: project,
		ServerCertPEM: string(certPEM), ClientCertPEM: string(certPEM), ClientKeyPEM: string(keyPEM)}
}

func testNativeWriter(t *testing.T, config incusapi.Config) *incusapi.Writer {
	t.Helper()
	client, err := incusapi.Connect(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	return writer
}

func testApplier(t *testing.T) (*Applier, *fixture, *journal.Journal, journal.Revision, *atomic.Bool) {
	t.Helper()
	f, config := testNativeConfig(t)
	writer := testNativeWriter(t, config)
	store, err := journal.Initialize(t.Context(), filepath.Join(t.TempDir(), "journal.db"), journal.Binding{
		Controller: uuid.New(), Server: uuid.New(), Source: uuid.New(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	revision, err := store.Activate(t.Context(), journal.Revision{}, strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	var allowed atomic.Bool
	allowed.Store(true)
	applier, err := New(writer, store, func(_ context.Context, _ manifest.Identity, _ journal.Revision) error {
		if !allowed.Load() {
			return ErrGuard
		}
		return nil
	}, Options{AllowPower: true})
	if err != nil {
		t.Fatal(err)
	}
	f.beforeMutation = func(r *http.Request) {
		key := instanceKey
		if strings.HasPrefix(r.URL.Path, volumePath) {
			key = volumeKey
		}
		entry, err := store.Get(t.Context(), key)
		if err != nil || entry.Pending == nil || entry.Pending.Phase != journal.Submitting {
			t.Errorf("mutation left the client without a durable intent: %+v, %v", entry, err)
		}
	}
	return applier, f, store, revision, &allowed
}

func desiredInstance() manifest.Instance {
	config := map[string]string{"limits.cpu": "1"}
	return manifest.Instance{Metadata: manifest.Metadata{Project: project, Name: name},
		Spec: manifest.InstanceSpec{PowerState: "Running", RootLifecycle: "Persistent", UpdatePolicy: "Manual", DeletionPolicy: "Retain",
			Incus: manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &config, Source: &manifest.ImageSource{
				Type: "image", Protocol: "oci", Server: "https://registry.example", Alias: "demo@sha256:" + strings.Repeat("a", 64),
			}},
		}}
}

func TestInstanceConvergesAndRecoversBeforeRetry(t *testing.T) {
	a, f, store, rev, allowed := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	check := func() {
		t.Helper()
		if err := a.Instance(ctx, instance, rev); err != nil {
			t.Fatal(err)
		}
	}
	check()
	check()
	f.change(func(s *fixture) {
		if s.workload.StatusCode != api.Running || s.changeCount != 2 {
			t.Fatalf("create + start and no-op calls: %v %d", s.workload.StatusCode, s.changeCount)
		}
		s.workload.Config["limits.cpu"] = "3"
		s.workload.Config["user.foreign"] = "preserve"
		s.etag++
		s.rejectUpdate = true
	})
	if err := a.Instance(ctx, instance, rev); !errors.Is(err, journal.ErrStale) {
		t.Fatalf("412 was not treated as a definitive rejection: %v", err)
	}
	check()
	f.change(func(s *fixture) {
		if s.workload.Config["limits.cpu"] != "1" || s.workload.Config["user.foreign"] != "" {
			t.Fatal("drift correction retained an omitted local field")
		}
		s.workload.Config["limits.cpu"] = "4"
		s.etag++
		s.loseResponse = true
	})
	if err := a.Instance(ctx, instance, rev); !errors.Is(err, journal.ErrUncertain) {
		t.Fatalf("lost response returned %v", err)
	}
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Pending == nil || entry.Pending.Phase != journal.Uncertain {
		t.Fatalf("lost mutation was not journaled: %+v, %v", entry, err)
	}
	if settled, err := a.Recover(ctx, instanceKey, rev); err != nil || settled.Pending != nil {
		t.Fatalf("read-only recovery did not settle the submitted operation: %v", err)
	}
	check()
	f.change(func(s *fixture) {
		if s.changeCount != 4 || s.workload.Config["limits.cpu"] != "1" {
			t.Fatal("recovery repeated a write")
		}
	})
	allowed.Store(false)
	if err := a.Instance(ctx, instance, rev); !errors.Is(err, ErrGuard) {
		t.Fatalf("unknown coverage returned %v", err)
	}
	allowed.Store(true)
	instance.Spec.Incus.Source.Alias = "demo:mutable"
	if err := a.Instance(ctx, instance, rev); !errors.Is(err, ErrImageChanged) {
		t.Fatalf("image replacement bypassed lifecycle: %v", err)
	}
}

func TestFailedNativeOperationReportsPendingIntentWithoutNativeError(t *testing.T) {
	a, daemon, store, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	const untrusted = "native operation failure with fixture-sentinel"
	daemon.change(func(f *fixture) {
		f.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			id, ok := strings.CutPrefix(r.URL.Path, "/1.0/operations/")
			if !ok || !f.operations[id] {
				return false
			}
			reply(w, http.StatusOK, api.Operation{ID: id, StatusCode: api.Failure, Err: untrusted})
			return true
		}
	})
	err := a.Instance(ctx, instance, rev)
	var recovery *RecoveryError
	if !errors.Is(err, ErrOperation) || !errors.As(err, &recovery) || strings.Contains(err.Error(), untrusted) {
		t.Fatalf("missing sanitized native operation failure: %v", err)
	}
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Pending == nil || entry.Applied != nil {
		t.Fatalf("failed create must remain unsettled: %+v, %v", entry, err)
	}
	info := recovery.Status()
	if info.Action != journal.Create || info.Phase != journal.Submitted || info.Intent != entry.Pending.ID ||
		info.Operation == uuid.Nil || info.Operation != entry.Pending.Operation || info.Revision != rev.Commit || info.Reason != "native_operation_failed" {
		t.Fatalf("unexpected recovery details: %+v", info)
	}
	if err := a.Instance(ctx, instance, rev); !errors.Is(err, ErrOperation) {
		t.Fatalf("failed create allowed another write: %v", err)
	}
	daemon.change(func(f *fixture) {
		if f.changeCount != 1 {
			t.Fatalf("failed create was repeated: %d writes", f.changeCount)
		}
	})
}

func TestPowerRecoverySeparatesResourceLimitsFromStartConditions(t *testing.T) {
	for _, test := range []struct {
		name    string
		mutate  func(*api.Instance)
		vm      bool
		blocked bool
	}{
		{name: "container resource limits", mutate: func(i *api.Instance) {
			i.Config["limits.cpu"] = "2"
			i.Config["limits.memory"] = "512MiB"
		}},
		{name: "VM resource limit", vm: true, blocked: true, mutate: func(i *api.Instance) {
			i.Config["limits.cpu"] = "2"
		}},
		{name: "startup configuration", blocked: true, mutate: func(i *api.Instance) {
			i.Config["environment.MODE"] = "external"
		}},
		{name: "unexpected stop", blocked: true, mutate: func(i *api.Instance) {
			i.StatusCode = api.Stopped
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, f, store, rev, _ := testApplier(t)
			ctx := t.Context()
			instance := desiredInstance()
			(*instance.Spec.Incus.Config)["limits.memory"] = "256MiB"
			(*instance.Spec.Incus.Config)["environment.MODE"] = "desired"
			if test.vm {
				instance.Spec.Incus.Type = api.InstanceTypeVM
				instance.Spec.Incus.Source = &manifest.ImageSource{Type: "image", Fingerprint: strings.Repeat("a", 64)}
			}
			f.change(func(s *fixture) {
				s.extraRoute = func(_ http.ResponseWriter, r *http.Request) bool {
					if strings.HasPrefix(r.URL.Path, "/1.0/operations/") && s.workload.StatusCode == api.Running {
						// Incus has applied the power request, while the journal has not verified it yet.
						test.mutate(s.workload)
						s.workload.Config["user.foreign"] = "preserve"
						s.etag++
						s.extraRoute = nil
					}
					return false
				}
			})
			applyErr := a.Instance(ctx, instance, rev)
			entry, err := store.Get(ctx, instanceKey)
			if err != nil {
				t.Fatal(err)
			}
			if test.blocked {
				var recovery *RecoveryError
				if !errors.Is(applyErr, ErrRecovery) || !errors.As(applyErr, &recovery) || entry.Pending == nil || entry.Pending.Action != journal.Power {
					t.Fatalf("start condition mismatch must leave the power intent pending, got %v", applyErr)
				}
				info := recovery.Status()
				if info.Reason != "native_postcondition_mismatch" || info.Intent != entry.Pending.ID || info.Operation != entry.Pending.Operation {
					t.Fatalf("missing power recovery details: %+v", info)
				}
				return
			}
			if applyErr != nil || entry.Pending != nil {
				t.Fatalf("resource-limit drift must allow the successful start to settle: %v", applyErr)
			}
			if err := a.Instance(ctx, instance, rev); err != nil {
				t.Fatal(err)
			}
			f.change(func(s *fixture) {
				if s.changeCount != 3 || s.workload.StatusCode != api.Running || s.workload.Config["limits.cpu"] != "1" ||
					s.workload.Config["limits.memory"] != "256MiB" || s.workload.Config["user.foreign"] != "" {
					t.Fatal("hot drift should remove local overrides in one update while preserving power")
				}
			})
		})
	}
}

func TestRecoverLegacyPowerIntent(t *testing.T) {
	a, _, store, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	instance.Spec.PowerState = "Stopped"
	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatal(err)
	}
	entry, live, err := a.entryAndRead(ctx, instanceKey, rev)
	if err != nil || entry.Applied == nil {
		t.Fatalf("load stopped instance: %v", err)
	}
	full, err := instanceProjection(live.instance.Writable(), entry.Applied.OwnedFields, api.Running)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := store.Prepare(ctx, journal.Request{
		Key: instanceKey, Revision: rev, Live: live.live(), Action: journal.Power,
		Lifecycle: entry.Applied.Lifecycle, DesiredHash: entry.Applied.Marker.Desired,
		Postcondition: full, OwnedFields: entry.Applied.OwnedFields, RootSource: entry.Applied.RootSource,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Submit(ctx, instanceKey, intent.ID, func(ctx context.Context, _ journal.Intent) (uuid.UUID, error) {
		return a.native.ChangePower(ctx, name, "start")
	}); err != nil {
		t.Fatal(err)
	}
	settled, err := a.Recover(ctx, instanceKey, rev)
	if err != nil || settled.Pending != nil || settled.Applied == nil || settled.Applied.ID != intent.ID {
		t.Fatalf("persisted full-projection intent did not settle: %v", err)
	}
}

func TestStageReintroducedRetainedBinding(t *testing.T) {
	a, f, store, initial, allowed := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	epoch := uuid.New()
	first, err := store.ActivateSnapshotWithBindings(ctx, initial, strings.Repeat("b", 40), 1, []manifest.Identity{instanceKey})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.StageInstance(ctx, instance, first); err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Applied == nil {
		t.Fatalf("stage did not record ownership: %v", err)
	}
	grant := policy.Binding{
		Project: project, Instance: name, ResourceID: entry.Applied.Marker.Resource,
		Provider: policy.Doppler, Env: map[string]string{"APP_KEY": "FIXTURE_KEY"},
	}
	publish := func(revision journal.Revision, grants ...policy.Binding) policy.Snapshot {
		t.Helper()
		outbox, err := store.PreparePolicy(ctx, revision, epoch, grants)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := policy.DecodeBundle(outbox.Data)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	old := publish(first, grant).Bundle.Bindings[0].ID
	removed, err := store.ActivateSnapshot(ctx, first, strings.Repeat("c", 40), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Retain(ctx, instanceKey, removed, entry.Applied.Marker); err != nil {
		t.Fatal(err)
	}
	returned, err := store.ActivateSnapshotWithBindings(ctx, removed, strings.Repeat("d", 40), 1, []manifest.Identity{instanceKey})
	if err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		s.workload.Config["image.type"] = "oci"
		s.workload.ExpandedConfig = s.workload.Config
	})
	if err := a.StageInstance(ctx, instance, returned); !errors.Is(err, journal.ErrStale) {
		t.Fatalf("the old grant must leave the policy before resuming: %v", err)
	}
	if revoked := publish(returned); len(revoked.Bundle.Bindings) != 0 {
		t.Fatal("old grant remained in the policy")
	}
	f.change(func(s *fixture) {
		s.workload.ExpandedDevices = api.DevicesMap{"ops-socket": {"path": "/ops-socket"}}
	})
	if err := a.StageInstance(ctx, instance, returned); !errors.Is(err, ErrLaunch) {
		t.Fatalf("the previous socket mount must be detached: %v", err)
	}
	f.change(func(s *fixture) { s.workload.ExpandedDevices = nil })
	allowed.Store(false)
	if err := a.StageInstance(ctx, instance, returned); !errors.Is(err, ErrGuard) {
		t.Fatalf("staging requires mutation authority: %v", err)
	}
	allowed.Store(true)
	if err := a.StageInstance(ctx, instance, returned); err != nil {
		t.Fatal(err)
	}
	latest := publish(returned, grant)
	if len(latest.Bundle.Bindings) != 1 || latest.Bundle.Bindings[0].ID == old || latest.Bundle.Bindings[0].ResourceID != grant.ResourceID {
		t.Fatal("reintroduced workload requires a new binding for the existing resource")
	}
	f.change(func(s *fixture) {
		if s.workload.StatusCode != api.Stopped || s.changeCount != 1 {
			t.Fatal("resuming retention wrote to or started the native instance")
		}
	})
}

func TestVolumeRetainsDataAndRejectsSharedProjectOrShrink(t *testing.T) {
	a, f, store, rev, _ := testApplier(t)
	config := map[string]string{"size": "20MiB"}
	volume := manifest.StorageVolume{Metadata: manifest.Metadata{Project: project, Name: volumeName},
		Spec: manifest.StorageVolumeSpec{Pool: pool, DeletionPolicy: "Retain",
			Incus: manifest.StorageVolumeFields{ContentType: "filesystem", Config: &config}}}
	ctx := t.Context()
	f.change(func(s *fixture) { s.inherited = true })
	if err := a.Volume(ctx, volume, rev); !errors.Is(err, ErrRead) {
		t.Fatalf("inherited volume scope returned %v", err)
	}
	f.change(func(s *fixture) { s.inherited = false })
	if err := a.Volume(ctx, volume, rev); err != nil {
		t.Fatal(err)
	}
	f.change(func(s *fixture) {
		s.volume.Config["user.external"] = "unchanged"
		s.volume.Config["security.shifted"] = "true"
		s.volumeETag++
	})
	if err := a.Volume(ctx, volume, rev); err != nil {
		t.Fatal(err)
	}
	config["size"] = "1MiB"
	if err := a.Volume(ctx, volume, rev); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("volume shrink returned %v", err)
	}
	config["size"] = "25MiB"
	if err := a.Volume(ctx, volume, rev); err != nil {
		t.Fatal(err)
	}
	if err := a.Retain(ctx, volumeKey, rev); err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(ctx, volumeKey)
	if err != nil || entry.Pending != nil || entry.Applied == nil || !entry.Applied.Retained {
		t.Fatalf("retention state: %+v, %v", entry, err)
	}
	f.change(func(s *fixture) {
		if s.changeCount != 2 || s.volume.Config["user.external"] != "unchanged" || s.volume.Config["security.shifted"] != "true" || s.volume.Config["size"] != "25MiB" {
			t.Fatal("retained volume lost state or caused an extra write")
		}
	})
}

func TestMutationGuardCanRevokeAfterIntentIsPrepared(t *testing.T) {
	a, f, store, rev, _ := testApplier(t)
	ctx := t.Context()
	a.guard = func(ctx context.Context, key manifest.Identity, _ journal.Revision) error {
		entry, err := store.Get(ctx, key)
		if err != nil {
			return err
		}
		if entry.Pending != nil && entry.Pending.Phase == journal.Submitting {
			return ErrGuard
		}
		return nil
	}
	if err := a.Instance(ctx, desiredInstance(), rev); !errors.Is(err, ErrGuard) {
		t.Fatalf("revoking coverage at submission returned %v", err)
	}
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Pending != nil || entry.Applied != nil {
		t.Fatalf("revoked mutation was not abandoned: %+v, %v", entry, err)
	}
	f.change(func(s *fixture) {
		if s.changeCount != 0 {
			t.Fatalf("revoked mutation reached the API: %d", s.changeCount)
		}
	})
}

func TestVolumeReplansAfterDescriptionOnlyChange(t *testing.T) {
	a, daemon, store, rev, _ := testApplier(t)
	ctx := t.Context()
	config := map[string]string{"user.managed": "desired"}
	volume := manifest.StorageVolume{
		Metadata: manifest.Metadata{Project: project, Name: volumeName},
		Spec: manifest.StorageVolumeSpec{Pool: pool, DeletionPolicy: "Retain",
			Incus: manifest.StorageVolumeFields{ContentType: "filesystem", Config: &config}},
	}
	if err := a.Volume(ctx, volume, rev); err != nil {
		t.Fatal(err)
	}
	before, err := store.Get(ctx, volumeKey)
	if err != nil || before.Applied == nil {
		t.Fatalf("initial apply did not settle: %v", err)
	}
	daemon.change(func(f *fixture) {
		f.volume.Config["user.managed"] = "drifted"
		f.volume.Description = "previous external description"
		f.volumeETag++
	})
	previousGuard := a.guard
	checks := 0
	a.guard = func(ctx context.Context, key manifest.Identity, revision journal.Revision) error {
		checks++
		if checks == 2 {
			daemon.change(func(f *fixture) {
				// Incus 7.7 leaves the volume ETag unchanged by a description edit.
				f.volume.Description = "new external description"
			})
		}
		return previousGuard(ctx, key, revision)
	}
	if err := a.Volume(ctx, volume, rev); !errors.Is(err, journal.ErrStale) {
		t.Fatalf("description-only edit returned %v, want stale plan", err)
	}
	after, err := store.Get(ctx, volumeKey)
	if err != nil || after.Pending != nil || after.Applied == nil || after.Applied.Marker != before.Applied.Marker {
		t.Fatalf("stale plan did not preserve the settled owner and clear the rejected intent: %v", err)
	}
	daemon.change(func(f *fixture) {
		if f.changeCount != 1 || f.volume.Config["user.managed"] != "drifted" {
			t.Fatal("the stale plan dispatched a volume update")
		}
	})
	a.guard = previousGuard
	if err := a.Volume(ctx, volume, rev); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(f *fixture) {
		if f.changeCount != 2 || f.volume.Config["user.managed"] != "desired" || f.volume.Description != "" {
			t.Fatal("the retried plan did not correct drift and remove the omitted description")
		}
	})
}

func TestVolumeCanRetryAfterFinalProjectPreflightFails(t *testing.T) {
	a, f, store, rev, _ := testApplier(t)
	ctx := t.Context()
	volume := manifest.StorageVolume{Metadata: manifest.Metadata{Project: project, Name: volumeName},
		Spec: manifest.StorageVolumeSpec{Pool: pool, DeletionPolicy: "Retain",
			Incus: manifest.StorageVolumeFields{ContentType: "filesystem"}}}
	testRetry := func(expectedWrites int) {
		t.Helper()
		f.change(func(s *fixture) {
			// The planning read and immediate read succeed. The adapter's
			// final project check fails before it dispatches the mutation.
			s.failProjectRead = s.projectReads + 3
		})
		if err := a.Volume(ctx, volume, rev); !errors.Is(err, ErrRead) {
			t.Fatalf("preflight failure returned %v", err)
		}
		entry, err := store.Get(ctx, volumeKey)
		if err != nil || entry.Pending != nil {
			t.Fatalf("preflight failure left an uncertain intent: %+v, %v", entry, err)
		}
		f.change(func(s *fixture) {
			if s.changeCount != expectedWrites-1 {
				t.Fatalf("unexpected mutation during failed preflight: %d", s.changeCount)
			}
		})
		if err := a.Volume(ctx, volume, rev); err != nil {
			t.Fatalf("replan after failed preflight: %v", err)
		}
		f.change(func(s *fixture) {
			if s.changeCount != expectedWrites {
				t.Fatalf("successful retry did not issue exactly one write: %d", s.changeCount)
			}
		})
	}
	testRetry(1)
	description := "updated volume"
	volume.Spec.Incus.Description = &description
	testRetry(2)
}

func TestConfirmedStartFollowedByCrashSettlesBeforeBackoff(t *testing.T) {
	a, daemon, store, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	restart := true
	instance.Spec.RestartOnCrash = &restart
	daemon.change(func(f *fixture) {
		f.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
			id, ok := strings.CutPrefix(r.URL.Path, "/1.0/operations/")
			if !ok || !f.operations[id] || f.workload == nil || f.workload.StatusCode != api.Running {
				return false
			}
			f.workload.StatusCode = api.Stopped
			reply(w, http.StatusOK, api.Operation{ID: id, StatusCode: api.Success})
			return true
		}
	})
	if err := a.Instance(ctx, instance, rev); !errors.Is(err, ErrStartExited) {
		t.Fatalf("start followed by crash returned %v", err)
	}
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Pending != nil || !entry.Started {
		t.Fatalf("confirmed start was not settled: %+v, %v", entry, err)
	}
	if err := a.Instance(ctx, instance, rev); !errors.Is(err, journal.ErrRestartBackoff) {
		t.Fatalf("immediate restart bypassed backoff: %v", err)
	}
	restart = false
	if err := a.Instance(ctx, instance, rev); !errors.Is(err, journal.ErrRestartDisabled) {
		t.Fatalf("restart opt-out was bypassed: %v", err)
	}
}

func TestInstanceRemovesNeverDeclaredMemoryOverride(t *testing.T) {
	a, daemon, _, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(s *fixture) {
		s.workload.Config["limits.memory"] = "1536MiB"
		s.workload.Config["user.foreign"] = "keep"
		s.workload.ExpandedConfig = api.ConfigMap{"limits.memory": "512MiB"}
		s.etag++
	})
	for range 2 {
		if err := a.Instance(ctx, instance, rev); err != nil {
			t.Fatal(err)
		}
	}
	daemon.change(func(s *fixture) {
		if _, exists := s.workload.Config["limits.memory"]; exists {
			t.Fatal("live-only memory override survived reconciliation")
		}
		if s.workload.Config["user.foreign"] != "" || s.workload.StatusCode != api.Running || s.changeCount != 3 {
			t.Fatalf("expected one live update removing both overrides and a no-op retry; writes=%d", s.changeCount)
		}
	})
}

func TestInstanceRemovesNeverDeclaredProtectionOverride(t *testing.T) {
	a, daemon, _, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(s *fixture) {
		s.workload.Config["security.protection.delete"] = "true"
		s.workload.Config["boot.autostart"] = "true"
		s.workload.Config["user.foreign"] = "keep"
		s.etag++
	})
	for range 2 {
		if err := a.Instance(ctx, instance, rev); err != nil {
			t.Fatal(err)
		}
	}
	daemon.change(func(s *fixture) {
		if _, exists := s.workload.Config["security.protection.delete"]; exists {
			t.Fatal("live-only protection override survived reconciliation")
		}
		if _, exists := s.workload.Config["boot.autostart"]; exists {
			t.Fatal("live-only boot.autostart override survived reconciliation")
		}
		if s.workload.Config["user.foreign"] != "" || s.workload.StatusCode != api.Running || s.changeCount != 3 {
			t.Fatalf("expected one live update removing both overrides and a no-op retry; writes=%d", s.changeCount)
		}
	})
}

func TestDecodedBootAutostartDefaultsReconcile(t *testing.T) {
	digest := strings.Repeat("a", 64)
	decodeOne := func(t *testing.T, yamlDoc string) manifest.Instance {
		t.Helper()
		set, err := manifest.Decode(project, strings.NewReader(yamlDoc))
		if err != nil {
			t.Fatal(err)
		}
		if len(set.Instances) != 1 {
			t.Fatalf("expected 1 instance, got %d", len(set.Instances))
		}
		return set.Instances[0]
	}

	t.Run("unbound running defaults to true and repairs drift", func(t *testing.T) {
		a, daemon, _, rev, _ := testApplier(t)
		ctx := t.Context()
		instance := decodeOne(t, `
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: `+name+`}
spec:
  incus:
    type: container
    source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo@sha256:`+digest+`"}
`)
		if err := a.Instance(ctx, instance, rev); err != nil {
			t.Fatal(err)
		}
		daemon.change(func(s *fixture) {
			if s.workload.Config["boot.autostart"] != "true" || s.workload.StatusCode != api.Running {
				t.Fatalf("unexpected initial workload state: status=%v config=%+v", s.workload.StatusCode, s.workload.Config)
			}
			s.workload.Config["boot.autostart"] = "false"
			s.workload.Config["boot.autorestart"] = "true"
			s.workload.Config["boot.autostart.priority"] = "10"
			s.etag++
		})
		if err := a.Instance(ctx, instance, rev); err != nil {
			t.Fatal(err)
		}
		daemon.change(func(s *fixture) {
			if s.workload.Config["boot.autostart"] != "true" {
				t.Fatalf("boot.autostart drift was not repaired to true: %+v", s.workload.Config)
			}
			// Crash recovery belongs to restartOnCrash, not native autorestart.
			for _, key := range []string{"boot.autorestart", "boot.autostart.priority"} {
				if _, exists := s.workload.Config[key]; exists {
					t.Fatalf("live %s override survived: %+v", key, s.workload.Config)
				}
			}
		})
	})

	t.Run("restartOnCrash false disables host start", func(t *testing.T) {
		a, daemon, _, rev, _ := testApplier(t)
		ctx := t.Context()
		instance := decodeOne(t, `
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: `+name+`}
spec:
  restartOnCrash: false
  incus:
    type: container
    source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo@sha256:`+digest+`"}
`)
		if err := a.Instance(ctx, instance, rev); err != nil {
			t.Fatal(err)
		}
		daemon.change(func(s *fixture) {
			if s.workload.Config["boot.autostart"] != "false" || s.workload.StatusCode != api.Running {
				t.Fatalf("restartOnCrash false did not disable host start: status=%v config=%+v", s.workload.StatusCode, s.workload.Config)
			}
		})
	})

	for _, tc := range []struct {
		name string
		yaml string
	}{
		{
			name: "stopped keeps autostart unset",
			yaml: `
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: ` + name + `}
spec:
  powerState: Stopped
  incus:
    type: container
    source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo@sha256:` + digest + `"}
`,
		},
		{
			name: "unmanaged keeps autostart unset",
			yaml: `
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: ` + name + `}
spec:
  incus:
    type: container
    source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo@sha256:` + digest + `"}
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, daemon, _, rev, _ := testApplier(t)
			ctx := t.Context()
			instance := decodeOne(t, tc.yaml)
			if err := a.Instance(ctx, instance, rev); err != nil {
				t.Fatal(err)
			}
			daemon.change(func(s *fixture) {
				if _, exists := s.workload.Config["boot.autostart"]; exists {
					t.Fatalf("unexpected boot.autostart on %s: %+v", tc.name, s.workload.Config)
				}
				s.workload.Config["boot.autostart"] = "true"
				s.etag++
			})
			if err := a.Instance(ctx, instance, rev); err != nil {
				t.Fatal(err)
			}
			daemon.change(func(s *fixture) {
				if _, exists := s.workload.Config["boot.autostart"]; exists {
					t.Fatalf("live boot.autostart override survived on %s: %+v", tc.name, s.workload.Config)
				}
			})
		})
	}

	t.Run("secret-bound running stages false", func(t *testing.T) {
		a, daemon, _, rev, _ := testApplier(t)
		ctx := t.Context()
		instance := decodeOne(t, `
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: doppler}
spec:
  type: localFile
  localFile: {volume: ops-broker-tokens, directory: tokens}
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: {name: bound-cfg}
spec:
  env:
    API_KEY: {valueFrom: {secretRef: {provider: doppler, key: API_KEY}}}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: `+name+`}
spec:
  configurationRefs: [{name: bound-cfg}]
  incus:
    type: container
    source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo@sha256:`+digest+`"}
`)
		if err := a.StageInstance(ctx, instance, rev); err != nil {
			t.Fatal(err)
		}
		daemon.change(func(s *fixture) {
			if s.workload.Config["boot.autostart"] != "false" || s.workload.Config["boot.autorestart"] != "false" ||
				s.workload.StatusCode != api.Stopped {
				t.Fatalf("secret-bound staging did not enforce boot.autostart=false: status=%v config=%+v", s.workload.StatusCode, s.workload.Config)
			}
		})
	})
}

func TestInstanceRemovesColdLocalDriftWithAuthorizedRestart(t *testing.T) {
	a, daemon, _, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	allowRestart := true
	instance.Spec.AllowRestart = &allowRestart
	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(s *fixture) {
		s.workload.Config["security.nesting"] = "true"
		s.workload.Config["volatile.test"] = "native"
		s.workload.Description = "local override"
		s.etag++
	})
	for range 2 {
		if err := a.Instance(ctx, instance, rev); err != nil {
			t.Fatal(err)
		}
	}
	daemon.change(func(s *fixture) {
		if s.workload.Config["security.nesting"] != "" || s.workload.Config["volatile.test"] != "native" ||
			s.workload.Description != "" || s.workload.StatusCode != api.Running || s.changeCount != 5 {
			t.Fatalf("expected stop, one cleanup update, restart and a no-op retry; writes=%d", s.changeCount)
		}
	})
}

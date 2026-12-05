package reconcile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestKVMImageImport(t *testing.T) {
	dir := os.Getenv("KVM_FIXTURE_DIR")
	if dir == "" {
		t.Skip("requires the disposable KVM acceptance runner")
	}
	read := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	listener, err := net.Listen("tcp", "10.77.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	artifact := &http.Server{Handler: http.FileServer(http.Dir(filepath.Join(dir, "images"))), ReadHeaderTimeout: time.Second}
	go func() {
		_ = artifact.ServeTLS(listener, filepath.Join(dir, "https.crt"), filepath.Join(dir, "https.key"))
	}()
	t.Cleanup(func() { _ = artifact.Close() })
	origin := "https://" + listener.Addr().String()

	cfg := incusapi.Config{Endpoint: "https://127.0.0.1:18443", Project: "image-proof",
		ServerCertPEM: string(read("server.crt")), ClientCertPEM: string(read("client.crt")), ClientKeyPEM: string(read("client.key"))}
	direct, err := incusapi.Connect(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	directWriter, err := incusapi.NewWriter(direct)
	if err != nil {
		t.Fatal(err)
	}
	proxy, interrupt := kvmRecoveryProxy(t, cfg, directWriter)
	cfg.Endpoint = proxy.URL
	cfg.ServerCertPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw}))
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	path := filepath.Join(dir, "journal")
	store, err := journal.Initialize(ctx, path, binding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	first, err := store.Activate(ctx, journal.Revision{}, strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	worker := incusapi.DiskWorkerConfig{Fingerprint: strings.TrimSpace(string(read("worker"))), Pool: "fixture-pool",
		Network: "ops-proof", Origins: []string{origin}}
	options := Options{AllowPower: true, PrepareDisk: func(ctx context.Context, image manifest.ImageSpec, guard func(context.Context) error) (string, func(), error) {
		return directWriter.PrepareDiskWorker(ctx, worker, binding.Controller, image, guard)
	}, RemoveDiskWorker: func(ctx context.Context, image manifest.ImageSpec) {
		directWriter.RemovePreparedDiskWorker(ctx, worker, binding.Controller, image)
	}}
	openApplier := func() (*Applier, *incusapi.Client) {
		client, err := incusapi.Connect(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		writer, err := incusapi.NewWriter(client)
		if err != nil {
			t.Fatal(err)
		}
		a, err := New(writer, store, func(context.Context, manifest.Identity, journal.Revision) error { return nil }, options)
		if err != nil {
			t.Fatal(err)
		}
		return a, client
	}
	restart := func(client *incusapi.Client) {
		client.Close()
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		store, err = journal.Open(ctx, path, binding)
		if err != nil {
			t.Fatal(err)
		}
	}
	arch := "x86_64"
	vmConfig := map[string]string{"security.secureboot": "false", "limits.memory": "256MiB", "limits.cpu": "1", "boot.autostart": "false"}
	devices := map[string]map[string]string{"root": {"type": "disk", "path": "/", "pool": "fixture-pool", "size": "96MiB"}}
	profiles := []string{}
	instance := manifest.Instance{Metadata: manifest.Metadata{Project: cfg.Project, Name: "tiny-proof"},
		Spec: manifest.InstanceSpec{RootLifecycle: "Persistent", UpdatePolicy: "Manual", PowerState: "Running",
			Incus: manifest.InstanceFields{Type: api.InstanceTypeVM, Architecture: &arch, Config: &vmConfig, Devices: &devices, Profiles: &profiles}}}
	disk := func(name string) manifest.ImageSpec {
		sum := sha256.Sum256(read("images/" + name + ".qcow2.xz"))
		return manifest.ImageSpec{Architecture: arch, Source: manifest.ImageSourceSpec{Disk: &manifest.DiskImageSource{
			Format: "qcow2", Compression: "xz", URL: origin + "/" + name + ".qcow2.xz", SHA256: hex.EncodeToString(sum[:]),
		}}}
	}

	image := disk("first")
	a, client := openApplier()
	interrupt.Store(1)
	if err := a.DiskInstance(ctx, instance, first, image); err == nil || interrupt.Load() != -1 {
		t.Fatalf("upload response interruption: %v (phase %d)", err, interrupt.Load())
	}
	restart(client)
	t.Log("reopened journal after losing a completed native image upload response")

	a, client = openApplier()
	interrupt.Store(2)
	if err := a.DiskInstance(ctx, instance, first, image); err == nil || interrupt.Load() != -2 {
		t.Fatalf("creation response interruption: %v (phase %d)", err, interrupt.Load())
	}
	restart(client)
	t.Log("reopened journal after losing a completed native VM create response")

	a, client = openApplier()
	defer client.Close()
	if err := a.DiskInstance(ctx, instance, first, image); err != nil {
		t.Fatal(err)
	}
	waitKVMConsole(t, ctx, instance.Metadata.Name, "INCUS77 ROOT MARKER CREATED")
	before, _, err := direct.GetInstance(ctx, instance.Metadata.Name)
	if err != nil || before.Config["volatile.base_image"] == "" || before.Config["volatile.uuid"] == "" {
		t.Fatalf("missing original VM identity: %v", err)
	}

	second, err := store.Activate(ctx, first, strings.Repeat("b", 40))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.DiskInstance(ctx, instance, second, disk("next")); !errors.Is(err, ErrImageChanged) {
		t.Fatalf("changed digest did not report pending update: %v", err)
	}
	after, _, err := direct.GetInstance(ctx, instance.Metadata.Name)
	if err != nil || after.Config["volatile.base_image"] != before.Config["volatile.base_image"] ||
		after.Config["volatile.uuid"] != before.Config["volatile.uuid"] || after.StatusCode != api.Running {
		t.Fatalf("digest change altered the running VM: %v", err)
	}
	// The EFI fixture is deliberately tiny and does not implement ACPI shutdown.
	for _, action := range [][]string{{"stop", "--force"}, {"start"}} {
		args := append([]string{"incus", "--project", cfg.Project}, action...)
		args = append(args, instance.Metadata.Name)
		if output, err := exec.CommandContext(ctx, "sudo", args...).CombinedOutput(); err != nil {
			t.Fatalf("test power cycle: %v: %s", err, output)
		}
	}
	waitKVMConsole(t, ctx, instance.Metadata.Name, "INCUS77 ROOT MARKER RETAINED")
	t.Log("guest retained its disk marker after the desired digest changed")
}

func waitKVMConsole(t *testing.T, ctx context.Context, name, marker string) {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	var output []byte
	for time.Now().Before(deadline) {
		output, _ = exec.CommandContext(ctx, "sudo", "incus", "--project", "image-proof", "console", name, "--show-log").CombinedOutput()
		if bytes.Contains(output, []byte(marker)) && bytes.Contains(output, []byte("INCUS77 BOOT REVISION 1")) {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("missing guest serial marker %q: %s", marker, output)
}

func kvmRecoveryProxy(t *testing.T, cfg incusapi.Config, direct *incusapi.Writer) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	upstream, err := url.Parse(cfg.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(cfg.ClientCertPEM), []byte(cfg.ClientKeyPEM))
	if err != nil {
		t.Fatal(err)
	}
	pin, _ := pem.Decode([]byte(cfg.ServerCertPEM))
	if pin == nil {
		t.Fatal("missing temporary daemon certificate")
	}
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	transport := &http.Transport{TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{pair}, InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, pin.Bytes) {
				return errors.New("wrong isolated daemon certificate")
			}
			return nil
		}}}
	proxy.Transport = transport
	var phase atomic.Int32
	proxy.ModifyResponse = func(response *http.Response) error {
		want := phase.Load()
		if response.Request.Method != http.MethodPost || response.StatusCode != http.StatusAccepted {
			return nil
		}
		if want == 1 && response.Request.URL.Path != "/1.0/images" ||
			want == 2 && response.Request.URL.Path != "/1.0/instances" && response.Request.URL.Path != "/1.0/virtual-machines" ||
			want <= 0 {
			return nil
		}
		defer func() { _ = response.Body.Close() }()
		var info struct {
			Operation string `json:"operation"`
		}
		if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&info); err != nil {
			return err
		}
		id, err := uuid.Parse(filepath.Base(info.Operation))
		if err != nil {
			return err
		}
		op, err := direct.WaitOperation(response.Request.Context(), id)
		if err == nil && op.StatusCode == api.Success {
			phase.Store(-want)
		}
		return errors.New("fixture deliberately dropped mutation response")
	}
	proxy.ErrorHandler = func(http.ResponseWriter, *http.Request, error) { panic(http.ErrAbortHandler) }
	server := httptest.NewTLSServer(proxy)
	t.Cleanup(server.Close)
	return server, &phase
}

package incusapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lxc/incus/v7/shared/api"
)

const testProject = "lab"

func newTestServer(t *testing.T, handler http.HandlerFunc) Config {
	t.Helper()
	return newTestMethodServer(t, "", handler)
}

func newTestMethodServer(t *testing.T, extraMethod string, handler http.HandlerFunc) Config {
	t.Helper()
	cfg, _ := newTestMethodServers(t, extraMethod, handler)
	return cfg
}

// newTestMethodServers starts one server per handler, like the members of a
// cluster: all present the same pinned certificate and trust the same client.
// The config's endpoint is the first server.
func newTestMethodServers(t *testing.T, extraMethod string, handlers ...http.HandlerFunc) (Config, []string) {
	t.Helper()
	certPEM, keyPEM := newTestIdentity(t)
	clientCAs := x509.NewCertPool()
	if !clientCAs.AppendCertsFromPEM(certPEM) {
		t.Fatal("could not load synthetic client certificate")
	}
	var shared []tls.Certificate
	var urls []string
	var pin []byte
	for _, handler := range handlers {
		server := startTestServer(t, extraMethod, handler)
		server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientCAs, Certificates: shared}
		server.StartTLS()
		t.Cleanup(server.Close)
		shared, pin = server.TLS.Certificates, server.Certificate().Raw
		urls = append(urls, server.URL)
	}
	return Config{
		Endpoint:      urls[0],
		Project:       testProject,
		ServerCertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pin})),
		ClientCertPEM: string(certPEM),
		ClientKeyPEM:  string(keyPEM),
	}, urls
}

func startTestServer(t *testing.T, extraMethod string, handler http.HandlerFunc) *httptest.Server {
	return httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		project := r.URL.Query().Get("project")
		// Server configuration is global; a raw PATCH /1.0 carries no project.
		serverConfig := r.URL.Path == "/1.0" && (project == testProject || project == "")
		poolRead := r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/1.0/storage-pools/") && !strings.Contains(strings.TrimPrefix(r.URL.Path, "/1.0/storage-pools/"), "/") && (project == "default" || project == "")
		if (r.Method != http.MethodGet && r.Method != extraMethod) || (project != testProject && !poolRead && !serverConfig) ||
			r.URL.Query().Has("all-projects") || r.Header.Get("X-Incus-authenticated") != "true" {
			t.Errorf("unexpected request: %s %s (auth required: %q)", r.Method, r.URL, r.Header.Get("X-Incus-authenticated"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		handler(w, r)
	}))
}

func newTestIdentity(t *testing.T) ([]byte, []byte) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
}

func reply(w http.ResponseWriter, metadata any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", `"rev1"`)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200, "metadata": metadata})
}

func replyServer(w http.ResponseWriter) {
	reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"instances", "storage", "network"}})
}

func replyError(w http.ResponseWriter, status int) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error_code": status, "error": http.StatusText(status)})
}

func connectTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	client, err := Connect(t.Context(), newTestServer(t, handler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

func TestProjectReads(t *testing.T) {
	resources := map[string]string{
		"/1.0/instances": "service", "/1.0/storage-pools/test-pool/volumes/custom": "scratch",
		"/1.0/profiles": "test-profile", "/1.0/networks": "test-network",
	}
	client := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/1.0" {
			replyServer(w)
			return
		}
		for path, name := range resources {
			resource := map[string]string{"name": name, "type": "custom", "project": testProject}
			if r.URL.Path == path {
				if r.URL.Query().Get("recursion") != "1" {
					t.Errorf("inventory request not recursive: %s", r.URL)
				}
				reply(w, []map[string]string{resource})
				return
			}
			if r.URL.Path == path+"/"+name {
				reply(w, resource)
				return
			}
		}
		t.Errorf("unexpected resource query %s", r.URL)
		replyError(w, http.StatusBadRequest)
	})

	ctx := t.Context()
	instances, err := client.ListInstances(ctx)
	if err != nil || len(instances) != 1 || instances[0].Name != "service" {
		t.Fatalf("instance inventory: %v, %v", instances, err)
	}
	volumes, err := client.ListCustomVolumes(ctx, "test-pool")
	if err != nil || len(volumes) != 1 || volumes[0].Name != "scratch" {
		t.Fatalf("custom volume inventory: %v, %v", volumes, err)
	}
	profiles, err := client.ListProfiles(ctx)
	if err != nil || len(profiles) != 1 || profiles[0].Name != "test-profile" {
		t.Fatalf("profile inventory: %v, %v", profiles, err)
	}
	networks, err := client.ListNetworks(ctx)
	if err != nil || len(networks) != 1 || networks[0].Name != "test-network" {
		t.Fatalf("network inventory: %v, %v", networks, err)
	}

	instance, etag, err := client.GetInstance(ctx, "service")
	if err != nil || etag != `"rev1"` || instance == nil || instance.Name != "service" {
		t.Fatalf("read instance: %v, %q, %v", instance, etag, err)
	}
	volume, etag, err := client.GetCustomVolume(ctx, "test-pool", "scratch")
	if err != nil || etag != `"rev1"` || volume == nil || volume.Name != "scratch" {
		t.Fatalf("read volume: %v, %q, %v", volume, etag, err)
	}
	profile, etag, err := client.GetProfile(ctx, "test-profile")
	if err != nil || etag != `"rev1"` || profile == nil || profile.Name != "test-profile" {
		t.Fatalf("read profile: %v, %q, %v", profile, etag, err)
	}
	network, etag, err := client.GetNetwork(ctx, "test-network")
	if err != nil || etag != `"rev1"` || network == nil || network.Name != "test-network" {
		t.Fatalf("read network: %v, %q, %v", network, etag, err)
	}
}

func TestFailedReadsPreserveErrors(t *testing.T) {
	started := make(chan struct{})
	client := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1.0":
			replyServer(w)
		case "/1.0/instances/forbidden":
			replyError(w, http.StatusForbidden)
		case "/1.0/instances/missing":
			replyError(w, http.StatusNotFound)
		case "/1.0/instances":
			replyError(w, http.StatusServiceUnavailable)
		case "/1.0/instances/blocked":
			close(started)
			<-r.Context().Done()
		default:
			t.Errorf("unexpected request to %s", r.URL)
		}
	})
	for name, status := range map[string]int{"forbidden": 403, "missing": 404} {
		got, _, err := client.GetInstance(t.Context(), name)
		if got != nil || !api.StatusErrorCheck(err, status) {
			t.Errorf("read %s: got %v, %v; want status %d", name, got, err, status)
		}
	}
	got, err := client.ListInstances(t.Context())
	if got != nil || !api.StatusErrorCheck(err, http.StatusServiceUnavailable) {
		t.Fatalf("failed inventory returned %v, %v", got, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, _, err := client.GetInstance(ctx, "blocked")
		finished <- err
	}()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal("request did not reach server")
	}
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled read returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled read did not return")
	}
}

func TestConnectRejectsUntrustedPeers(t *testing.T) {
	t.Run("wrong server certificate", func(t *testing.T) {
		config := newTestServer(t, func(http.ResponseWriter, *http.Request) {
			t.Error("request reached the server with a mismatched pin")
		})
		config.ServerCertPEM = config.ClientCertPEM
		_, err := Connect(t.Context(), config)
		if err == nil || !strings.Contains(err.Error(), "does not match the Incus pin") {
			t.Fatalf("unexpected error for mismatched pin: %v", err)
		}
	})
	t.Run("no API trust", func(t *testing.T) {
		config := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
			reply(w, map[string]any{"auth": "untrusted"})
		})
		_, err := Connect(t.Context(), config)
		if err == nil || !strings.Contains(err.Error(), "not authenticated by Incus") {
			t.Fatalf("unexpected error for missing API trust: %v", err)
		}
	})
	t.Run("redirect", func(t *testing.T) {
		config := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/1.0" {
				t.Errorf("followed a redirect to %s", r.URL)
				return
			}
			http.Redirect(w, r, "/other?project=lab", http.StatusTemporaryRedirect)
		})
		_, err := Connect(t.Context(), config)
		if err == nil {
			t.Fatal("unexpected success for redirected endpoint")
		}
	})
}

func TestReadbackNeedsOnlyAuthenticatedProjectInventory(t *testing.T) {
	config := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/1.0/instances" || r.URL.Query().Get("recursion") != "1" {
			t.Errorf("readback unexpectedly used %s", r.URL)
			replyError(w, http.StatusForbidden)
			return
		}
		reply(w, []api.Instance{{Name: "fixture-reconciler"}})
	})
	client, err := ConnectReadback(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	instances, err := client.ListInstances(t.Context())
	if err != nil || len(instances) != 1 || instances[0].Name != "fixture-reconciler" {
		t.Fatalf("readback received %v, %v", instances, err)
	}
}

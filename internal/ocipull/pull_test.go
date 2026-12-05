package ocipull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestFetchPinnedPrivateLayout(t *testing.T) {
	for _, scheme := range []string{"basic", "bearer"} {
		t.Run(scheme, func(t *testing.T) { testPrivateLayout(t, scheme) })
	}
}

func testPrivateLayout(t *testing.T, scheme string) {
	t.Helper()
	config := []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]},"config":{"Entrypoint":["/bin/test"]}}`)
	configDigest := sha256Digest(config)
	manifest := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",
		"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`, configDigest, len(config)))
	digest := sha256Digest(manifest)
	credential := policy.RegistryCredentials{Username: "fixture", Password: "rotated"}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			if r.Header.Get("Authorization") != "" {
				t.Error("discovery unexpectedly included auth")
			}
			challenge := `Basic realm="fixture"`
			if scheme == "bearer" {
				challenge = fmt.Sprintf(`Bearer realm="https://%s/token",service="fixture"`, r.Host)
			}
			w.Header().Set("WWW-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		user, pass, ok := r.BasicAuth()
		basic := ok && user == "fixture" && pass == "rotated"
		if r.URL.Path == "/token" && scheme == "bearer" {
			if r.URL.Query().Get("scope") != "repository:team/app:pull" || !basic {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"token":"synthetic-registry-token"}`)
			return
		}
		if scheme == "basic" && !basic || scheme == "bearer" && r.Header.Get("Authorization") != "Bearer synthetic-registry-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/team/app/manifests/" + digest:
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_, _ = w.Write(manifest)
		case "/v2/team/app/blobs/" + configDigest:
			_, _ = w.Write(config)
		default:
			t.Error("request escaped the pinned repository")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	target := policy.RegistryTarget{Registry: server.URL, Repository: "team/app", Digest: digest}
	var network NetworkPolicy
	if scheme == "bearer" {
		if _, err := fetch(t.Context(), t.TempDir(), target, credential, "x86_64", network, server.Client().Transport); err == nil {
			t.Fatal("pull followed an unapproved token endpoint")
		}
		network.TokenEndpoints = []string{server.URL + "/token"}
	}
	path, err := fetch(t.Context(), t.TempDir(), target, credential, "x86_64", network, server.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	for hash, expected := range map[string][]byte{digest: manifest, configDigest: config} {
		got, err := os.ReadFile(filepath.Join(path, "blobs", "sha256", strings.TrimPrefix(hash, "sha256:")))
		if err != nil || string(got) != string(expected) {
			t.Fatalf("missing or corrupted verified blob: %v", err)
		}
	}
	credential.Password = "expired"
	if _, err := fetch(t.Context(), t.TempDir(), target, credential, "x86_64", network, server.Client().Transport); err == nil {
		t.Fatal("pull accepted an expired registry password")
	}
}

func sha256Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestRegistryTransportRejectsCredentialEscape(t *testing.T) {
	var called bool
	transport := &scopedTransport{origin: "https://registry.example", repository: "team/app",
		policy: NetworkPolicy{TokenEndpoints: []string{"https://registry.example/token"}, BlobOrigins: []string{"https://storage.example"}},
		inner: transportFunc(func(*http.Request) (*http.Response, error) {
			called = true
			return nil, ErrPull
		})}
	for _, tc := range []struct {
		url, auth string
		want      bool
	}{
		{"https://registry.example/v2/team/other/manifests/sha256:" + strings.Repeat("a", 64), "Basic synthetic", false},
		{"https://registry.example/token?scope=repository%3Ateam%2Fapp%3Apush", "Basic synthetic", false},
		{"https://registry.example/token?scope=repository%3Ateam%2Fother%3Apull", "Basic synthetic", false},
		{"https://registry.example/token?scope=repository%3Ateam%2Fapp%3Apull", "Basic synthetic", true},
		{"https://auth.example/token?scope=repository%3Ateam%2Fapp%3Apull", "Basic synthetic", false},
		{"https://storage.example/layer", "Bearer synthetic", false},
		{"https://storage.example/layer", "", true},
		{"http://registry.example/v2/", "", false},
	} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		called = false
		_, _ = transport.RoundTrip(req)
		if called != tc.want {
			t.Errorf("%s reached upstream = %t, want %t", tc.url, called, tc.want)
		}
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

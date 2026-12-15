package incusapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func TestParseClusterID(t *testing.T) {
	id := uuid.New()
	if got, err := ParseClusterID(id.String()); err != nil || got != id {
		t.Fatalf("canonical ID: %v %v", got, err)
	}
	if _, err := ParseClusterID(""); !errors.Is(err, ErrClusterIDMissing) {
		t.Fatalf("missing ID: %v", err)
	}
	for _, value := range []string{"not-a-uuid", uuid.Nil.String(), strings.ToUpper(id.String()), "{" + id.String() + "}"} {
		if _, err := ParseClusterID(value); !errors.Is(err, ErrClusterIDInvalid) {
			t.Errorf("%q: %v", value, err)
		}
	}
}

// fakeServerConfig serves GET and PATCH /1.0 with an ETag-guarded config.
type fakeServerConfig struct {
	mu     sync.Mutex
	config map[string]string
	puts   int
}

func (f *fakeServerConfig) handle(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/1.0" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			replyError(w, http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == http.MethodPatch {
			var patch struct{ Config map[string]string }
			if r.Header.Get("If-Match") != `"rev1"` || json.NewDecoder(r.Body).Decode(&patch) != nil || len(patch.Config) != 1 {
				replyError(w, http.StatusPreconditionFailed)
				return
			}
			merged := map[string]string{}
			for key, value := range f.config {
				merged[key] = value
			}
			for key, value := range patch.Config {
				merged[key] = value
			}
			f.config, f.puts = merged, f.puts+1
			reply(w, map[string]any{})
			return
		}
		reply(w, map[string]any{"auth": "trusted", "api_extensions": []string{"instances", "storage", "network"},
			"config": f.config})
	}
}

func clusterIDClient(t *testing.T, fake *fakeServerConfig) *Writer {
	t.Helper()
	client, err := Connect(t.Context(), newTestMethodServer(t, http.MethodPatch, fake.handle(t)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	writer, err := NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	return writer
}

func TestEnsureClusterIDKeepsExistingAndCreatesMissing(t *testing.T) {
	existing := uuid.New()
	fake := &fakeServerConfig{config: map[string]string{ClusterIDKey: existing.String(), "core.https_address": ":8443"}}
	writer := clusterIDClient(t, fake)
	if got, err := writer.EnsureClusterID(t.Context(), uuid.New()); err != nil || got != existing || fake.puts != 0 {
		t.Fatalf("existing ID was not preserved: %v %v puts=%d", got, err, fake.puts)
	}
	if observed := writer.ObserveClusterID(t.Context()); observed.Action != "unchanged" {
		t.Fatalf("existing ID plan: %+v", observed)
	}

	fake.config = map[string]string{"core.https_address": ":8443"}
	if observed := writer.ObserveClusterID(t.Context()); observed.Action != "create" {
		t.Fatalf("missing ID plan: %+v", observed)
	}
	if _, err := writer.ClusterID(t.Context()); !errors.Is(err, ErrClusterIDMissing) {
		t.Fatalf("missing ID read: %v", err)
	}
	proposed := uuid.New()
	got, err := writer.EnsureClusterID(t.Context(), proposed)
	if err != nil || got != proposed || fake.puts != 1 || fake.config["core.https_address"] != ":8443" {
		t.Fatalf("missing ID was not created with the other keys kept: %v %v %v", got, err, fake.config)
	}

	fake.config = map[string]string{ClusterIDKey: "malformed"}
	if _, err := writer.EnsureClusterID(t.Context(), uuid.New()); !errors.Is(err, ErrClusterIDInvalid) || fake.puts != 1 {
		t.Fatalf("malformed ID was overwritten: %v", err)
	}
	if observed := writer.ObserveClusterID(t.Context()); observed.Action != "blocked" {
		t.Fatalf("malformed ID plan: %+v", observed)
	}
}

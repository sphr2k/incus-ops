package instancedns

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/option"
	externaldns "sigs.k8s.io/external-dns/incus-ops-cloudflare"
)

func TestExternalDNSScopedClient(t *testing.T) {
	t.Setenv("CF_API_TOKEN", "ambient-token")
	for _, token := range []string{"broker-token-one", "broker-token-two"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+token || r.URL.Path != "/zones/test-zone" {
				t.Error("unexpected authorization or zone scope")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"success":true,"result":{"id":"test-zone","name":"example.net"}}`)
		}))
		client := cloudflare.NewClient(option.WithBaseURL(server.URL), option.WithAPIToken(token))
		provider := externaldns.NewWithClient(client, "test-zone", "example.net")
		zones, err := provider.Zones(t.Context())
		server.Close()
		if err != nil || len(zones) != 1 || zones[0].Name != "example.net" {
			t.Fatalf("unexpected zone result: %v", err)
		}
	}
}

func TestExternalDNSRecordContract(t *testing.T) {
	const recordPath = "/zones/test-zone/dns_records"
	const hostname = "web.example.net"
	owns := Record{ID: "owned", Name: hostname, Type: "A", Content: "192.0.2.1", TTL: 1, Comment: "incus-ops:fixture"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == recordPath:
			if r.URL.Query().Get("name.exact") != hostname {
				t.Error("missing exact name filter")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": []Record{owns}})
		case r.Method == http.MethodPost && r.URL.Path == recordPath:
			var record Record
			if err := json.NewDecoder(r.Body).Decode(&record); err != nil ||
				record.Name != hostname || record.Type != "A" || record.Content != owns.Content ||
				record.Comment != owns.Comment || record.Proxied {
				t.Error("invalid DNS-only record creation")
			}
			_, _ = fmt.Fprint(w, `{"success":true,"result":{"id":"owned"}}`)
		case r.Method == http.MethodPut && r.URL.Path == recordPath+"/owned":
			var record Record
			if err := json.NewDecoder(r.Body).Decode(&record); err != nil ||
				record.Name != hostname || record.Type != "CNAME" || record.Content != "ingress.example.net" ||
				record.Comment != owns.Comment || record.Proxied {
				t.Error("invalid owned record replacement")
			}
			_, _ = fmt.Fprint(w, `{"success":true,"result":{"id":"owned"}}`)
		default:
			t.Errorf("unexpected Cloudflare request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client := cloudflare.NewClient(option.WithBaseURL(server.URL), option.WithAPIToken("fixture"))
	adapter := newExternalDNS(client, "test-zone", "example.net")
	got, err := adapter.List(t.Context(), hostname)
	if err != nil || len(got) != 1 || got[0] != owns {
		t.Fatalf("unexpected raw record inventory: %v", err)
	}
	if err := adapter.Create(t.Context(), owns); err != nil {
		t.Fatal(err)
	}
	desired := owns
	desired.Type, desired.Content = "CNAME", "ingress.example.net"
	if err := adapter.Update(t.Context(), owns.ID, desired); err != nil {
		t.Fatal(err)
	}
}

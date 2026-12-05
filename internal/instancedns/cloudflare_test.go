package instancedns

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCloudflareClientUsesExactNameAndDNSOnlyRecord(t *testing.T) {
	zone := strings.Repeat("a", 32)
	id := strings.Repeat("b", 32)
	record := Record{Type: "A", Name: "web.example.net", Content: "203.0.113.8", TTL: 1, Comment: "ownership"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-token" {
			t.Error("authorization missing")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		path := "/zones/" + zone
		switch {
		case r.Method == http.MethodGet && r.URL.Path == path:
			_, _ = fmt.Fprintf(w, `{"success":true,"result":{"name":"example.net","id":%q}}`, zone)
		case r.Method == http.MethodGet && r.URL.Path == path+"/dns_records":
			if r.URL.Query().Get("name.exact") != record.Name {
				t.Error("expected an exact name filter")
			}
			_, _ = fmt.Fprint(w, `{"success":true,"result":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == path+"/dns_records",
			r.Method == http.MethodPut && r.URL.Path == path+"/dns_records/"+id:
			var got Record
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got != record {
				t.Errorf("unexpected Cloudflare record input: %+v: %v", got, err)
			}
			_, _ = fmt.Fprint(w, `{"success":true,"result":{}}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	client := &Cloudflare{server.URL, "synthetic-token", zone, server.Client()}
	ctx := t.Context()
	if err := client.CheckZone(ctx, "example.net"); err != nil {
		t.Fatal(err)
	}
	if err := client.CheckZone(ctx, "other.example"); err == nil {
		t.Fatal("mismatched zone was accepted")
	}
	if records, err := client.List(ctx, record.Name); err != nil || len(records) != 0 {
		t.Fatalf("list: %v, %v", records, err)
	}
	if err := client.Create(ctx, record); err != nil {
		t.Fatal(err)
	}
	if err := client.Update(ctx, id, record); err != nil {
		t.Fatal(err)
	}
}

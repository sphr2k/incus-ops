package incusapi

import (
	"net/http"
	"testing"

	"github.com/lxc/incus/v7/shared/api"
)

const otherWorkerImage = "3333333333333333333333333333333333333333333333333333333333333333"

func TestWithReconcilerFingerprint(t *testing.T) {
	settings := DiskWorkerConfig{Pool: "local", Network: "egress", Origins: []string{"https://images.example"}}
	for _, tc := range []struct {
		name        string
		cfg         DiskWorkerConfig
		reconciler  string
		handler     func(t *testing.T, w http.ResponseWriter, r *http.Request)
		fingerprint string
		valid       bool
	}{
		{
			name: "derived from the reconciler's base image", cfg: settings, reconciler: "reconciler",
			handler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/1.0/instances/reconciler" {
					t.Errorf("unexpected request %s", r.URL)
				}
				reply(w, api.Instance{Name: "reconciler", Config: map[string]string{"volatile.base_image": workerImage}})
			},
			fingerprint: workerImage, valid: true,
		},
		{
			name: "explicit fingerprint is kept without a request", cfg: DiskWorkerConfig{Fingerprint: otherWorkerImage,
				Pool: "local", Network: "egress", Origins: []string{"https://images.example"}}, reconciler: "reconciler",
			handler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
				t.Errorf("explicit fingerprint still read the reconciler: %s", r.URL)
				replyError(w, http.StatusBadRequest)
			},
			fingerprint: otherWorkerImage, valid: true,
		},
		{
			name: "missing reconciler leaves the worker unconfigured", cfg: settings, reconciler: "reconciler",
			handler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
				replyError(w, http.StatusNotFound)
			},
		},
		{
			name: "base image that is not a digest leaves the worker unconfigured", cfg: settings, reconciler: "reconciler",
			handler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
				reply(w, api.Instance{Name: "reconciler", Config: map[string]string{"volatile.base_image": "latest"}})
			},
		},
		{
			name: "undetermined reconciler name leaves the worker unconfigured", cfg: settings, reconciler: "",
			handler: func(t *testing.T, w http.ResponseWriter, r *http.Request) {
				t.Errorf("empty reconciler name still read an instance: %s", r.URL)
				replyError(w, http.StatusBadRequest)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := connectTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/1.0" {
					replyServer(w)
					return
				}
				tc.handler(t, w, r)
			})
			writer, err := NewWriter(client)
			if err != nil {
				t.Fatal(err)
			}
			got := writer.WithReconcilerFingerprint(t.Context(), tc.cfg, tc.reconciler)
			if got.Fingerprint != tc.fingerprint {
				t.Fatalf("fingerprint = %q, want %q", got.Fingerprint, tc.fingerprint)
			}
			if got.Valid() != tc.valid {
				t.Fatalf("Valid() = %t, want %t", got.Valid(), tc.valid)
			}
		})
	}
}

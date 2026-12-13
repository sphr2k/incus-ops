package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func TestPreDispatchUpdateInstanceDenialAbortsPendingIntent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		message string
		wantErr error
	}{
		{
			name:    "http-400-policy-denial",
			code:    http.StatusBadRequest,
			message: "Failed checking if instance update allowed: Invalid device: Attaching disks not backed by a pool is forbidden",
			wantErr: ErrUnsupported,
		},
		{
			name:    "http-400-validation",
			code:    http.StatusBadRequest,
			message: "Invalid device option",
			wantErr: ErrUnsupported,
		},
		{
			name:    "http-403-forbidden",
			code:    http.StatusForbidden,
			message: "Not authorized to attach host device",
			wantErr: ErrUnsupported,
		},
		{
			name:    "http-412-precondition-failed",
			code:    http.StatusPreconditionFailed,
			message: "ETag does not match",
			wantErr: journal.ErrStale,
		},
		{
			name:    "http-422-unprocessable",
			code:    http.StatusUnprocessableEntity,
			message: "Unprocessable instance update",
			wantErr: ErrUnsupported,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, f, store, rev, _ := testApplier(t)
			ctx := t.Context()
			desired := desiredInstance()
			if err := a.Instance(ctx, desired, rev); err != nil {
				t.Fatal(err)
			}

			// Mutate desired config so UpdateInstance is triggered, and make
			// the fake Incus server reject PUT synchronously without an op UUID.
			cfg := map[string]string{"limits.cpu": "2"}
			desired.Spec.Incus.Config = &cfg
			f.change(func(s *fixture) {
				s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method == http.MethodPut && r.URL.Path == "/1.0/instances/"+name {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(tc.code)
						_, _ = fmt.Fprintf(w, `{"type":"error","error_code":%d,"error":%q}`, tc.code, tc.message)
						return true
					}
					return false
				}
			})

			err := a.Instance(ctx, desired, rev)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got err %v, want %v", err, tc.wantErr)
			}
			entry, err := store.Get(ctx, instanceKey)
			if err != nil {
				t.Fatal(err)
			}
			if entry.Pending != nil {
				t.Fatalf("expected pending intent to be aborted, got %+v", entry.Pending)
			}
			entries, err := store.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if e.Pending != nil {
					t.Fatalf("expected pendingOperations == 0, found pending on %s: %+v", e.Key, e.Pending)
				}
			}
		})
	}
}

func TestBoundInstancePreDispatchUpdateDenialAbortsPendingIntent(t *testing.T) {
	a, f, store, rev, _ := testApplier(t)
	ctx := t.Context()
	desired := desiredInstance()
	if err := a.Instance(ctx, desired, rev); err != nil {
		t.Fatal(err)
	}
	// Mark the instance as an OCI container without boot.autostart set,
	// so disableNativeBoot (part of the bound lifecycle) invokes UpdateInstance.
	f.change(func(s *fixture) {
		s.workload.Config["image.type"] = "oci"
		s.workload.ExpandedConfig = s.workload.Config
		s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPut && r.URL.Path == "/1.0/instances/"+name {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"type":"error","error_code":400,"error":"Invalid device: Attaching disks not backed by a pool is forbidden"}`))
				return true
			}
			return false
		}
	})
	entry, err := store.Get(ctx, instanceKey)
	if err != nil {
		t.Fatal(err)
	}
	live, err := a.read(ctx, instanceKey)
	if err != nil {
		t.Fatal(err)
	}
	err = a.disableNativeBoot(ctx, instanceKey, rev, entry, live)
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("disableNativeBoot: got %v, want ErrUnsupported", err)
	}
	after, err := store.Get(ctx, instanceKey)
	if err != nil {
		t.Fatal(err)
	}
	if after.Pending != nil {
		t.Fatalf("expected pending intent to be aborted, got %+v", after.Pending)
	}
}

func seedUncertainUpdate(t *testing.T, a *Applier, f *fixture, store *journal.Journal, rev journal.Revision, opID uuid.UUID) (journal.Entry, journal.Marker) {
	t.Helper()
	ctx := t.Context()
	desired := desiredInstance()
	if err := a.Instance(ctx, desired, rev); err != nil {
		t.Fatal(err)
	}
	// Record a stable volatile.uuid on the instance and commit one update so
	// entry.Applied.NativeUUID is populated for identity divergence tests.
	f.change(func(s *fixture) {
		s.workload.Config["volatile.uuid"] = uuid.NewString()
	})
	cfg := map[string]string{"limits.cpu": "2"}
	desired.Spec.Incus.Config = &cfg
	if err := a.Instance(ctx, desired, rev); err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(ctx, instanceKey)
	if err != nil || entry.Applied == nil || entry.Applied.NativeUUID == "" {
		t.Fatalf("seed applied entry with native UUID: %+v, %v", entry, err)
	}
	live, err := a.read(ctx, instanceKey)
	if err != nil {
		t.Fatal(err)
	}
	newHash := journal.Hash([]byte("new-desired-spec"))
	postHash := journal.Hash([]byte("new-postcondition"))
	intent, err := store.Prepare(ctx, journal.Request{
		Key:           instanceKey,
		Revision:      rev,
		Action:        journal.Update,
		Live:          live.live(),
		DesiredHash:   newHash,
		Postcondition: postHash,
		RootSource:    entry.Applied.RootSource,
		OwnedFields:   []ownership.Field{{Kind: ownership.Config, Name: "limits.cpu"}},
		Lifecycle:     entry.Applied.Lifecycle,
	})
	if err != nil {
		t.Fatal(err)
	}
	err = store.Submit(ctx, instanceKey, intent.ID, func(context.Context, journal.Intent) (uuid.UUID, error) {
		return opID, errors.New("simulated uncertain dispatch")
	})
	if !errors.Is(err, journal.ErrUncertain) {
		t.Fatalf("expected ErrUncertain, got %v", err)
	}
	updated, err := store.Get(ctx, instanceKey)
	if err != nil || updated.Pending == nil || updated.Pending.Phase != journal.Uncertain {
		t.Fatalf("expected uncertain pending intent, got %+v, %v", updated, err)
	}
	return updated, entry.Applied.Marker
}

func serveAuthoritativeOperations(f *fixture, operationsJSON string) {
	fingerprint := strings.Repeat("a", 64)
	f.change(func(s *fixture) {
		s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			switch strings.TrimSuffix(r.URL.Path, "/") {
			case "/1.0":
				w.Header().Set("ETag", `"fixture-config"`)
				reply(w, http.StatusOK, map[string]any{
					"auth": "trusted", "auth_user_method": "tls", "auth_user_name": fingerprint,
					"api_extensions": []string{"projects", "storage", "instances", "instances_rebuild", "container_backup"},
					"environment":    map[string]any{"architectures": []string{"x86_64"}},
					"config":         map[string]string{"authorization.client.tls": "allow"},
				})
				return true
			case "/1.0/certificates/" + fingerprint:
				reply(w, http.StatusOK, map[string]any{"type": "client", "fingerprint": fingerprint, "restricted": false})
				return true
			case "/1.0/operations":
				reply(w, http.StatusOK, json.RawMessage(operationsJSON))
				return true
			}
			return false
		}
	})
}

func TestRecoverAbortsStaleUnappliedUpdate(t *testing.T) {
	a, f, store, rev, _ := testApplier(t)
	ctx := t.Context()
	_, appliedMarker := seedUncertainUpdate(t, a, f, store, rev, uuid.Nil)
	serveAuthoritativeOperations(f, "{}")

	settled, err := a.Recover(ctx, instanceKey, rev)
	if err != nil {
		t.Fatalf("Recover failed: %v", err)
	}
	if settled.Pending != nil {
		t.Fatalf("expected stale unapplied update to be aborted, got pending %+v", settled.Pending)
	}
	if settled.Applied == nil || settled.Applied.Marker != appliedMarker {
		t.Fatalf("expected previous applied marker %+v to remain intact, got %+v", appliedMarker, settled.Applied)
	}
}

func TestRecoverPreservesUncertainUpdateWhileOperationActive(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fixture)
	}{
		{
			name: "running-project-operation",
			setup: func(f *fixture) {
				serveAuthoritativeOperations(f, `{"running":[{"id":"00000000-0000-4000-8000-000000000001","status_code":103}]}`)
			},
		},
		{
			name: "non-authoritative-operation-inventory",
			setup: func(f *fixture) {
				// Default fixture lacks authoritative TLS cert / config ETag.
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, f, store, rev, _ := testApplier(t)
			ctx := t.Context()
			seedUncertainUpdate(t, a, f, store, rev, uuid.Nil)
			tc.setup(f)

			_, err := a.Recover(ctx, instanceKey, rev)
			var recErr *RecoveryError
			if !errors.As(err, &recErr) || recErr.Status().Reason != "native_operation_unavailable" {
				t.Fatalf("got err %v, want RecoveryError(native_operation_unavailable)", err)
			}
			entry, err := store.Get(ctx, instanceKey)
			if err != nil {
				t.Fatal(err)
			}
			if entry.Pending == nil {
				t.Fatalf("expected pending intent to remain intact while operation may still be active")
			}
		})
	}
}

func TestRecoverRejectsIdentityDivergenceAsNativeIdentityMismatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opID   uuid.UUID
		mutate func(s *fixture, applied journal.Marker)
	}{
		{
			name: "diverged-owner",
			mutate: func(s *fixture, applied journal.Marker) {
				m := applied
				m.Controller = uuid.New()
				for k, v := range m.Values() {
					s.workload.Config[k] = v
				}
			},
		},
		{
			name: "diverged-source",
			mutate: func(s *fixture, applied journal.Marker) {
				m := applied
				m.Source = uuid.New()
				for k, v := range m.Values() {
					s.workload.Config[k] = v
				}
			},
		},
		{
			name: "diverged-resource",
			mutate: func(s *fixture, applied journal.Marker) {
				m := applied
				m.Resource = uuid.New()
				for k, v := range m.Values() {
					s.workload.Config[k] = v
				}
			},
		},
		{
			name: "diverged-native-uuid",
			mutate: func(s *fixture, _ journal.Marker) {
				s.workload.Config["volatile.uuid"] = uuid.NewString()
			},
		},
		{
			name: "unexpected-desired-hash",
			mutate: func(s *fixture, applied journal.Marker) {
				m := applied
				m.Desired = journal.Hash([]byte("third-unknown-desired"))
				for k, v := range m.Values() {
					s.workload.Config[k] = v
				}
			},
		},
		{
			name: "dispatched-operation-present",
			opID: uuid.New(),
			mutate: func(s *fixture, _ journal.Marker) {
				// Operation UUID is non-nil (and 404 expired on Incus);
				// live still has previous applied marker, so recovery must
				// not abort without an authoritative operation proof.
				s.extraRoute = func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method == http.MethodGet && r.URL.Path[:len("/1.0/operations/")] == "/1.0/operations/" {
						replyError(w, http.StatusNotFound)
						return true
					}
					return false
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, f, store, rev, _ := testApplier(t)
			ctx := t.Context()
			_, appliedMarker := seedUncertainUpdate(t, a, f, store, rev, tc.opID)
			f.change(func(s *fixture) {
				tc.mutate(s, appliedMarker)
			})

			_, err := a.Recover(ctx, instanceKey, rev)
			var recErr *RecoveryError
			if !errors.As(err, &recErr) || recErr.Status().Reason != "native_identity_mismatch" {
				t.Fatalf("got err %v, want RecoveryError(native_identity_mismatch)", err)
			}
			entry, err := store.Get(ctx, instanceKey)
			if err != nil {
				t.Fatal(err)
			}
			if entry.Pending == nil {
				t.Fatalf("expected pending intent to remain fail-closed on %s", tc.name)
			}
		})
	}
}

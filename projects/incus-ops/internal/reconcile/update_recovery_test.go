package reconcile

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
)

func TestRejectedInstanceUpdateCanReconcileAgain(t *testing.T) {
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
			f.change(func(s *fixture) {
				if s.changeCount != 2 || s.workload.Config["limits.cpu"] != "1" || s.workload.StatusCode != api.Running {
					t.Fatal("rejected update changed the workload")
				}
				s.intercept = nil
			})
			a = freshApplier(t, a, store)
			if err := a.Instance(ctx, desired, rev); err != nil {
				t.Fatal(err)
			}
			f.change(func(s *fixture) {
				if s.changeCount != 3 || s.workload.Config["limits.cpu"] != "2" || s.workload.StatusCode != api.Running {
					t.Fatal("fresh reconciliation did not apply the update once")
				}
			})
		})
	}
}

func TestRejectedBoundBootUpdateLeavesInstanceRunning(t *testing.T) {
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
	f.change(func(s *fixture) {
		if s.changeCount != 2 || nativeBootDisabled(s.workload) || s.workload.StatusCode != api.Running {
			t.Fatal("rejected bound boot update changed the workload")
		}
	})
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
					"api_extensions": []string{"projects", "storage", "instances", "instances_rebuild"},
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

func TestInterruptedUpdateReconcilesCurrentDesired(t *testing.T) {
	for _, afterEffect := range []bool{false, true} {
		label := "before-effect"
		if afterEffect {
			label = "after-effect"
		}
		t.Run(label, func(t *testing.T) {
			a, f, store, rev, _ := testApplier(t)
			ctx := t.Context()
			desired := desiredInstance()
			f.change(func(s *fixture) {
				s.afterPower = func(*http.Request) {
					s.workload.Config["volatile.uuid"] = uuid.NewString()
					s.afterPower = nil
				}
			})
			if err := a.Instance(ctx, desired, rev); err != nil {
				t.Fatal(err)
			}
			interrupted, err := store.Activate(ctx, rev, strings.Repeat("b", 40))
			if err != nil {
				t.Fatal(err)
			}
			(*desired.Spec.Incus.Config)["limits.cpu"] = "2"
			f.change(func(s *fixture) {
				if afterEffect {
					s.loseResponse = true
				} else {
					s.intercept = func(w http.ResponseWriter, r *http.Request) bool {
						if r.Method != http.MethodPut || r.URL.Path != "/1.0/instances/"+name {
							return false
						}
						s.loseResponse = true
						s.accept(w)
						return true
					}
				}
			})
			if err := a.Instance(ctx, desired, interrupted); !errors.Is(err, ErrRecovery) {
				t.Fatalf("interrupted update returned %v", err)
			}
			writes, cpu := 2, "1"
			if afterEffect {
				writes, cpu = 3, "2"
			}
			f.change(func(s *fixture) {
				if s.changeCount != writes || s.workload.Config["limits.cpu"] != cpu {
					t.Fatal("fixture did not interrupt at the intended write boundary")
				}
			})
			current, err := store.Activate(ctx, interrupted, strings.Repeat("c", 40))
			if err != nil {
				t.Fatal(err)
			}
			(*desired.Spec.Incus.Config)["limits.cpu"] = "3"
			serveAuthoritativeOperations(f, "{}")
			a = freshApplier(t, a, store)
			for range 2 {
				if err := a.Instance(ctx, desired, current); err != nil {
					t.Fatal(err)
				}
			}
			f.change(func(s *fixture) {
				if s.changeCount != writes+1 || s.workload.Config["limits.cpu"] != "3" || s.workload.StatusCode != api.Running {
					t.Fatal("current desired configuration did not converge in one update")
				}
			})
		})
	}
}

func TestInterruptedUpdateRejectsDifferentNativeIdentity(t *testing.T) {
	for _, field := range []string{"controller", "source", "resource", "incarnation"} {
		t.Run(field, func(t *testing.T) {
			a, f, store, rev, _ := testApplier(t)
			ctx := t.Context()
			desired := desiredInstance()
			if err := a.Instance(ctx, desired, rev); err != nil {
				t.Fatal(err)
			}
			f.change(func(s *fixture) { s.workload.Config["volatile.uuid"] = uuid.NewString() })
			(*desired.Spec.Incus.Config)["limits.cpu"] = "2"
			if err := a.Instance(ctx, desired, rev); err != nil {
				t.Fatal(err)
			}
			before, err := store.Get(ctx, instanceKey)
			if err != nil || before.Applied == nil || before.Applied.NativeUUID == "" {
				t.Fatalf("seed native identity: %v", err)
			}
			(*desired.Spec.Incus.Config)["limits.cpu"] = "3"
			f.change(func(s *fixture) { s.loseResponse = true })
			if err := a.Instance(ctx, desired, rev); !errors.Is(err, ErrRecovery) {
				t.Fatalf("interrupted update returned %v", err)
			}
			f.change(func(s *fixture) {
				marker := before.Applied.Marker
				switch field {
				case "controller":
					marker.Controller = uuid.New()
				case "source":
					marker.Source = uuid.New()
				case "resource":
					marker.Resource = uuid.New()
				case "incarnation":
					s.workload.Config["volatile.uuid"] = uuid.NewString()
				}
				if field != "incarnation" {
					for key, value := range marker.Values() {
						s.workload.Config[key] = value
					}
				}
				s.etag++
				s.beforeMutation = func(*http.Request) { t.Error("identity mismatch reached the native mutation API") }
			})
			serveAuthoritativeOperations(f, "{}")
			a = freshApplier(t, a, store)
			if err := a.Instance(ctx, desired, rev); !errors.Is(err, journal.ErrOwnership) && !errors.Is(err, ErrRecovery) {
				t.Fatalf("identity mismatch returned %v", err)
			}
			after, err := store.Get(ctx, instanceKey)
			if err != nil || after.Applied == nil || after.Applied.Marker != before.Applied.Marker ||
				after.Applied.NativeUUID != before.Applied.NativeUUID {
				t.Fatalf("identity mismatch replaced the recorded owner: %v", err)
			}
		})
	}
}

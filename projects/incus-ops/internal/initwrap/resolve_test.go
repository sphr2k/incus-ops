//go:build linux || darwin

package initwrap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const testBinding = "b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestResolveRetriesTemporaryFailuresAndReturnsFreshValues(t *testing.T) {
	var calls atomic.Int32
	contract := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "{}" || r.Method != http.MethodPost || r.URL.Path != policy.ResolvePath ||
			r.Header.Get("Authorization") != "" {
			t.Error("unexpected workload request")
		}
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(policy.ResolveFailure{Code: policy.RateLimited})
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(policy.ResolveFailure{Code: policy.ProviderUnavailable})
		default:
			value := "third-synthetic\nmulti-line"
			if calls.Load() == 4 {
				value = "fresh-synthetic"
			}
			_ = json.NewEncoder(w).Encode(policy.Resolution{Version: policy.Version, BindingID: testBinding,
				Generation: 3, Env: map[string]string{"APP_KEY": value, "EMPTY": ""}})
		}
	})
	for _, expected := range []string{"third-synthetic\nmulti-line", "fresh-synthetic"} {
		values, err := resolve(t.Context(), contract)
		if err != nil || values.Env["APP_KEY"] != expected || values.Env["EMPTY"] != "" {
			t.Fatal("resolution did not yield the authorized current values")
		}
	}
	if calls.Load() != 4 {
		t.Fatal("unexpected validation or retry behavior")
	}
}

func TestResolveRejectsUnauthorizedOrInvalidReplies(t *testing.T) {
	const prefix = `{"version":1,"bindingId":"` + testBinding + `","generation":2,"env":`
	for _, test := range []struct {
		name string
		code int
		body string
	}{
		{"false binding", 200, strings.Replace(prefix, testBinding, "b-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", 1) + `{"APP_KEY":"secret","EMPTY":""}}`},
		{"stale", 200, strings.Replace(prefix, `"generation":2`, `"generation":1`, 1) + `{"APP_KEY":"secret","EMPTY":""}}`},
		{"duplicate binding", 200, strings.Replace(prefix, `"generation":2`, `"generation":2,"bindingId":"`+testBinding+`"`, 1) + `{"APP_KEY":"secret","EMPTY":""}}`},
		{"wrong keys", 200, prefix + `{"OTHER_KEY":"secret","EMPTY":""}}`},
		{"extra key", 200, prefix + `{"APP_KEY":"secret","EMPTY":"","EXTRA":"unexpected"}}`},
		{"null", 200, prefix + `{"APP_KEY":null,"EMPTY":""}}`},
		{"invalid process env", 200, prefix + `{"APP_KEY":"private\u0000data","EMPTY":""}}`},
		{"duplicate env name", 200, prefix + `{"APP_KEY":"first","APP_KEY":"second","EMPTY":""}}`},
		{"oversized value", 200, prefix + `{"APP_KEY":"` + strings.Repeat("x", maxExecString) + `","EMPTY":""}}`},
		{"oversized body", 200, strings.Repeat(" ", policy.MaxResolutionBody+1)},
		{"missing key", 503, `{"code":"SECRET_MISSING"}`},
		{"revoked", 403, `{"code":"BINDING_REVOKED"}`},
		{"unexpected redirect", 307, "private response"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			contract := fixture(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", "https://example.test/unexpected")
				w.WriteHeader(test.code)
				_, _ = io.WriteString(w, test.body)
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			values, err := resolve(ctx, contract)
			if values.Env != nil || !errors.Is(err, ErrProtocol) || calls.Load() != 1 {
				t.Fatal("invalid reply was accepted, reported without redaction, or retried")
			}
		})
	}
}

func TestResolveTimesOutWithoutReturningPartialEnvironment(t *testing.T) {
	contract := fixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(policy.ResolveFailure{Code: policy.ProviderUnavailable})
	})
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	values, err := resolve(ctx, contract)
	if values.Env != nil || !errors.Is(err, ErrUnavailable) || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("unavailable broker did not fail closed")
	}
}

func TestContractAndEnvironment(t *testing.T) {
	contract := fixture(t, func(http.ResponseWriter, *http.Request) {})
	path := filepath.Join(t.TempDir(), "contract.json")
	raw, err := json.Marshal(contract)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o400); err != nil {
		t.Fatal(err)
	}
	decoded, err := readContract(path)
	if err != nil || !reflect.DeepEqual(decoded, contract) {
		t.Fatal("valid contract was rejected")
	}
	if err := os.Symlink(path, path+".link"); err != nil {
		t.Fatal(err)
	}
	if _, err := readContract(path + ".link"); !errors.Is(err, ErrContract) {
		t.Fatal("symlink was accepted as the launch contract")
	}
	decoded.ExpectedEnv = []string{"PATH"}
	if err := decoded.validate(); !errors.Is(err, ErrContract) {
		t.Fatal("contract lets a secret override PATH")
	}
	values := map[string]string{"APP_KEY": "new\nvalue", "EMPTY": ""}
	env := inject([]string{"KEEP=yes", "APP_KEY=old", "KEEP=duplicate"}, contract.ExpectedEnv, values)
	if !reflect.DeepEqual(env, []string{"KEEP=yes", "APP_KEY=new\nvalue", "EMPTY="}) {
		t.Fatal("invalid environment merge")
	}
}

func fixture(t *testing.T, handler http.HandlerFunc) Contract {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "iop.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, policy.SocketFile)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	_ = server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return Contract{Version: policy.Version, BindingID: testBinding, MinGeneration: 2, Socket: socket,
		Argv: []string{"/opt/app", "", "two words", "a\"b'c", "\\x"}, ExpectedEnv: []string{"APP_KEY", "EMPTY"}}
}

func TestRunReportsFinalExecFailureAfterPreparation(t *testing.T) {
	const receipt = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	calls := make(chan string, 3)
	contract := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls <- r.URL.Path
		if r.URL.Path == policy.ResolvePath {
			w.Header().Set(policy.StartupHeader, receipt)
			_ = json.NewEncoder(w).Encode(policy.Resolution{Version: policy.Version, BindingID: testBinding,
				Generation: 3, Env: map[string]string{"APP_KEY": "fixture-value", "EMPTY": ""}})
			return
		}
		if r.Header.Get(policy.StartupHeader) != receipt {
			t.Error("startup report did not match the delivered receipt")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	dir := t.TempDir()
	// LookPath accepts this executable file, but the kernel rejects its format.
	program := filepath.Join(dir, "invalid-executable")
	if err := os.WriteFile(program, []byte("synthetic invalid executable format\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	contract.Argv = []string{program}
	data, err := contract.Encode()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "contract.json")
	if err := os.WriteFile(path, data, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), path); !errors.Is(err, ErrExec) {
		t.Fatalf("run returned %v, want ErrExec", err)
	}
	close(calls)
	var got []string
	for path := range calls {
		got = append(got, path)
	}
	if want := []string{policy.ResolvePath, policy.ConfirmPath, policy.StartupFailedPath}; !reflect.DeepEqual(got, want) {
		t.Fatalf("startup sequence = %v, want %v", got, want)
	}
}

// A failure before the exec withdraws the preparation: the receipt was
// issued, but the startup is never confirmed.
func TestRunWithdrawsPreparationWhenPreStartFails(t *testing.T) {
	const receipt = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	calls := make(chan string, 3)
	contract := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls <- r.URL.Path
		if r.URL.Path == policy.ResolvePath {
			w.Header().Set(policy.StartupHeader, receipt)
			_ = json.NewEncoder(w).Encode(policy.Resolution{Version: policy.Version, BindingID: testBinding,
				Generation: 3, Env: map[string]string{"APP_KEY": "fixture-value", "EMPTY": ""}})
			return
		}
		if r.Header.Get(policy.StartupHeader) != receipt {
			t.Error("withdrawal did not carry the delivered receipt")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	dir := t.TempDir()
	program := filepath.Join(dir, "app")
	if err := os.WriteFile(program, []byte("synthetic executable\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	contract.Argv = []string{program}
	contract.PreStart = []PreStartStep{{Name: "fixture", Argv: []string{filepath.Join(dir, "missing-prestart")}, TimeoutSeconds: 5}}
	data, err := contract.Encode()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "contract.json")
	if err := os.WriteFile(path, data, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), path); err == nil {
		t.Fatal("a failing pre-start step returned success")
	}
	close(calls)
	var got []string
	for path := range calls {
		got = append(got, path)
	}
	if want := []string{policy.ResolvePath, policy.StartupFailedPath}; !reflect.DeepEqual(got, want) {
		t.Fatalf("startup sequence = %v, want %v", got, want)
	}
}

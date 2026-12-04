// Package broker resolves workload environments through binding-specific handlers.
package broker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	resolvePath        = "/v1/resolve"
	maxRequestBytes    = 1 << 10
	maxBindingRequests = 4
	maxBrokerRequests  = 16
	bodyReadTimeout    = 2 * time.Second
	resolveTimeout     = 10 * time.Second
	bindingRefill      = 2 * time.Second
	brokerRefill       = time.Second
)

// Resolution is the versioned workload response. Keys are environment names.
type Resolution struct {
	Version    int               `json:"version"`
	BindingID  string            `json:"bindingId"`
	Generation uint64            `json:"generation"`
	Env        map[string]string `json:"env"`
}

// Resolver shares a provider and concurrency budget across workload bindings.
type Resolver struct {
	provider Provider
	slots    chan struct{}
	budget   requestBudget
}

func NewResolver(provider Provider) *Resolver {
	return &Resolver{
		provider: provider,
		slots:    make(chan struct{}, maxBrokerRequests),
		budget:   newRequestBudget(maxBrokerRequests, brokerRefill),
	}
}

// Binding is associated with exactly one Unix listener by the policy manager.
// The server must set a write deadline so revocation can drain active responses.
type Binding struct {
	resolver   *Resolver
	id         string
	generation uint64
	env        map[string]string
	keys       []string
	slots      chan struct{}
	lifetime   context.Context
	cancel     context.CancelFunc

	mu     sync.Mutex
	budget requestBudget
}

// Bind fixes the authorization of a listener independently of the HTTP request.
func (r *Resolver) Bind(id string, generation uint64, env map[string]string) (*Binding, error) {
	if !policy.ValidBindingID(id) || generation == 0 {
		return nil, errors.New("invalid listener binding")
	}
	keys, err := bindingKeys(env)
	if err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.Background())
	return &Binding{
		resolver: r, id: id, generation: generation, env: maps.Clone(env), keys: keys,
		slots: make(chan struct{}, maxBindingRequests), lifetime: lifetime, cancel: cancel,
		budget: newRequestBudget(maxBindingRequests, bindingRefill),
	}, nil
}

func bindingKeys(env map[string]string) ([]string, error) {
	if len(env) == 0 || len(env) > maxSelectionBytes {
		return nil, errors.New("invalid listener environment")
	}
	keys := make([]string, 0, len(env))
	for name, key := range env {
		if !policy.ValidEnvName(name) {
			return nil, errors.New("invalid environment name")
		}
		keys = append(keys, key)
	}
	return secretSelection(keys)
}

func (b *Binding) setGeneration(generation uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.generation = generation
}

// Revoke cancels in-flight fetches and waits for any response already writing.
func (b *Binding) Revoke() {
	b.cancel()
	b.mu.Lock()
	b.mu.Unlock() //nolint:staticcheck // Wait for a response that has already started writing.
}

type requestBudget struct {
	mu         sync.Mutex
	burst      int
	interval   time.Duration
	tokens     int
	lastRefill time.Time
}

func newRequestBudget(burst int, interval time.Duration) requestBudget {
	return requestBudget{burst: burst, interval: interval, tokens: burst, lastRefill: time.Now()}
}

func (b *requestBudget) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	refill := time.Since(b.lastRefill) / b.interval
	b.tokens = min(b.burst, b.tokens+int(refill))
	b.lastRefill = b.lastRefill.Add(refill * b.interval)
	if b.tokens == 0 {
		return false
	}
	b.tokens--
	return true
}

func (b *Binding) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "close")
	if r.Method != http.MethodPost || r.URL.Path != resolvePath || r.URL.RawQuery != "" {
		writeFailure(w, http.StatusBadRequest, "PROTOCOL_ERROR")
		return
	}
	if b.lifetime.Err() != nil {
		writeFailure(w, http.StatusForbidden, "BINDING_REVOKED")
		return
	}
	if !acquire(b.slots) {
		writeFailure(w, http.StatusTooManyRequests, "RATE_LIMITED")
		return
	}
	defer func() { <-b.slots }()

	valid := b.readRequest(w, r)
	if b.lifetime.Err() != nil {
		writeFailure(w, http.StatusForbidden, "BINDING_REVOKED")
		return
	}
	if !valid {
		writeFailure(w, http.StatusBadRequest, "PROTOCOL_ERROR")
		return
	}
	if !b.budget.take() || !acquire(b.resolver.slots) {
		writeFailure(w, http.StatusTooManyRequests, "RATE_LIMITED")
		return
	}
	defer func() { <-b.resolver.slots }()
	if !b.resolver.budget.take() {
		writeFailure(w, http.StatusTooManyRequests, "RATE_LIMITED")
		return
	}

	ctx, cancel := context.WithTimeout(b.lifetime, resolveTimeout)
	defer cancel()
	stop := context.AfterFunc(r.Context(), cancel)
	defer stop()
	if b.lifetime.Err() != nil {
		writeFailure(w, http.StatusForbidden, "BINDING_REVOKED")
		return
	}
	env, err := b.resolve(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.lifetime.Err() != nil:
		writeFailure(w, http.StatusForbidden, "BINDING_REVOKED")
	case ctx.Err() != nil:
		writeFailure(w, http.StatusServiceUnavailable, "PROVIDER_UNAVAILABLE")
	case errors.Is(err, ErrSecretMissing):
		writeFailure(w, http.StatusServiceUnavailable, "SECRET_MISSING")
	case errors.Is(err, ErrProviderRateLimited):
		writeFailure(w, http.StatusTooManyRequests, "RATE_LIMITED")
	case err != nil:
		writeFailure(w, http.StatusServiceUnavailable, "PROVIDER_UNAVAILABLE")
	default:
		body, err := json.Marshal(Resolution{Version: policy.Version, BindingID: b.id, Generation: b.generation, Env: env})
		if err != nil || len(body) > maxResponseBytes {
			writeFailure(w, http.StatusServiceUnavailable, "PROVIDER_UNAVAILABLE")
			return
		}
		_, _ = w.Write(body)
	}
}

func (b *Binding) readRequest(w http.ResponseWriter, r *http.Request) bool {
	controller := http.NewResponseController(w)
	err := controller.SetReadDeadline(time.Now().Add(bodyReadTimeout))
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return false
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(b.lifetime, func() {
		_ = controller.SetReadDeadline(time.Now())
		close(interrupted)
	})
	defer func() {
		if !stop() {
			// The deadline callback must finish before the handler returns.
			<-interrupted
		}
	}()

	var request map[string]json.RawMessage
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	return err == nil && json.Unmarshal(raw, &request) == nil && request != nil && len(request) == 0
}

func (b *Binding) resolve(ctx context.Context) (map[string]string, error) {
	values, err := b.resolver.provider.Resolve(ctx, b.keys)
	if err != nil {
		return nil, err
	}
	env := make(map[string]string, len(b.env))
	size := 0
	for name, key := range b.env {
		value, found := values[key]
		if !found || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return nil, ErrSecretMissing
		}
		size += len(name) + len(value)
		if size > maxResponseBytes {
			return nil, ErrProviderResponse
		}
		env[name] = value
	}
	return env, nil
}

func acquire(slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func writeFailure(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code string `json:"code"`
	}{Code: code})
}

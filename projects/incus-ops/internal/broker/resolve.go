// Package broker resolves workload environments through binding-specific handlers.
package broker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/time/rate"

	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

const (
	resolvePath        = policy.ResolvePath
	maxRequestBytes    = 1 << 10
	maxBindingRequests = 4
	maxBrokerRequests  = 16
	bodyReadTimeout    = 2 * time.Second
	resolveTimeout     = 10 * time.Second
	bindingRefill      = 2 * time.Second
	brokerRefill       = time.Second
)

// Resolver shares a provider and concurrency budget across workload bindings.
type Resolver struct {
	provider Provider
	slots    chan struct{}
	limiter  *rate.Limiter
	metrics  *telemetry.Broker
}

func NewResolver(provider Provider) *Resolver {
	return &Resolver{
		provider: provider,
		slots:    make(chan struct{}, maxBrokerRequests),
		limiter:  rate.NewLimiter(rate.Every(brokerRefill), maxBrokerRequests),
	}
}

// Binding is associated with exactly one Unix listener by the policy manager.
// The server must set a write deadline so revocation can drain active responses.
type Binding struct {
	resolver        *Resolver
	id              string
	resourceID      uuid.UUID
	generation      uint64
	env             map[string]string
	files           map[string]string
	fileActivations map[string]string
	keys            []string
	outputs         map[string]policy.Projection
	slots           chan struct{}
	lifetime        context.Context
	cancel          context.CancelFunc
	now             func() time.Time

	mu       sync.Mutex
	limiter  *rate.Limiter
	refresh  *bindingRefresh
	material *residentMaterial
}

// Bind fixes the authorization of a listener independently of the HTTP request.
func (r *Resolver) Bind(id string, generation uint64, env map[string]string) (*Binding, error) {
	return r.bind(id, generation, env, nil)
}

func (r *Resolver) bind(id string, generation uint64, env, files map[string]string) (*Binding, error) {
	return r.bindOutputs(id, generation, env, files, nil)
}

func (r *Resolver) bindOutputs(id string, generation uint64, env, files map[string]string, outputs map[string]policy.Projection) (*Binding, error) {
	if !policy.ValidBindingID(id) || generation == 0 {
		return nil, errors.New("invalid listener binding")
	}
	keys, err := bindingKeys(env, files)
	if err != nil {
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.Background())
	return &Binding{
		resolver: r, id: id, generation: generation, env: maps.Clone(env), files: maps.Clone(files), keys: keys, outputs: maps.Clone(outputs),
		slots: make(chan struct{}, maxBindingRequests), lifetime: lifetime, cancel: cancel,
		limiter: rate.NewLimiter(rate.Every(bindingRefill), maxBindingRequests),
	}, nil
}

func bindingKeys(env, files map[string]string) ([]string, error) {
	count := len(env) + len(files)
	if count == 0 || count > maxSelectionBytes {
		return nil, errors.New("invalid listener outputs")
	}
	keys := make([]string, 0, count)
	for name, key := range env {
		if !policy.ValidEnvName(name) {
			return nil, errors.New("invalid environment name")
		}
		keys = append(keys, key)
	}
	for target, key := range files {
		if !policy.ValidSecretFile(target) {
			return nil, errors.New("invalid secret file target")
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	size := 0
	for _, key := range keys {
		size += len(key) + 3
		if size > maxSelectionBytes || !policy.ValidSecretKey(key) {
			return nil, errors.New("invalid listener selection")
		}
	}
	return keys, nil
}

func (b *Binding) setGeneration(generation uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.generation = generation
}

// Revoke cancels in-flight fetches, waits for any response already writing,
// and clears resident RAM material.
func (b *Binding) Revoke() {
	b.cancel()
	b.mu.Lock()
	b.clearMaterialLocked()
	b.mu.Unlock()
}

func (b *Binding) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == policy.ConfirmPath && r.Method == http.MethodPost && r.URL.RawQuery == "" {
		b.confirmStartup(w, r)
		return
	}
	if r.URL.Path == policy.StartupFailedPath && r.Method == http.MethodPost && r.URL.RawQuery == "" {
		b.failStartup(w, r)
		return
	}
	outcome := telemetry.BrokerResponseError
	if b.resolver.metrics != nil {
		started := time.Now()
		defer func() { b.resolver.metrics.Request(started, outcome) }()
	}
	fail := func(status int, failure string, result telemetry.BrokerOutcome) {
		outcome = result
		writeFailure(w, status, failure)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "close")
	isMaterialize := r.URL.Path == policy.MaterializePath
	if r.Method != http.MethodPost || (!isMaterialize && r.URL.Path != resolvePath) || r.URL.RawQuery != "" {
		fail(http.StatusBadRequest, policy.ProtocolError, telemetry.BrokerInvalidRequest)
		return
	}
	if b.lifetime.Err() != nil {
		fail(http.StatusForbidden, policy.BindingRevoked, telemetry.BrokerRevoked)
		return
	}
	if !acquire(b.slots) {
		fail(http.StatusTooManyRequests, policy.RateLimited, telemetry.BrokerRateLimited)
		return
	}
	defer func() { <-b.slots }()

	valid := b.readRequest(w, r)
	if b.lifetime.Err() != nil {
		fail(http.StatusForbidden, policy.BindingRevoked, telemetry.BrokerRevoked)
		return
	}
	if !valid {
		fail(http.StatusBadRequest, policy.ProtocolError, telemetry.BrokerInvalidRequest)
		return
	}
	if !b.limiter.Allow() || !acquire(b.resolver.slots) {
		fail(http.StatusTooManyRequests, policy.RateLimited, telemetry.BrokerRateLimited)
		return
	}
	defer func() { <-b.resolver.slots }()
	if !b.resolver.limiter.Allow() {
		fail(http.StatusTooManyRequests, policy.RateLimited, telemetry.BrokerRateLimited)
		return
	}

	ctx, cancel := context.WithTimeout(b.lifetime, resolveTimeout)
	defer cancel()
	stop := context.AfterFunc(r.Context(), cancel)
	defer stop()
	if b.lifetime.Err() != nil {
		fail(http.StatusForbidden, policy.BindingRevoked, telemetry.BrokerRevoked)
		return
	}
	b.mu.Lock()
	result, handled, err := b.resolvePushedLocked(isMaterialize)
	if !handled {
		b.mu.Unlock()
		if isMaterialize {
			result, err = b.resolveLive(ctx)
		} else {
			result, err = b.resolve(ctx)
		}
		b.mu.Lock()
		// A push can arrive while a local provider lookup is in flight.
		if pushed, handled, pushErr := b.resolvePushedLocked(isMaterialize); handled {
			result, err = pushed, pushErr
		}
	}
	defer b.mu.Unlock()
	switch {
	case b.lifetime.Err() != nil:
		fail(http.StatusForbidden, policy.BindingRevoked, telemetry.BrokerRevoked)
	case ctx.Err() != nil:
		fail(http.StatusServiceUnavailable, policy.ProviderUnavailable, telemetry.BrokerProviderUnavailable)
	case errors.Is(err, ErrSecretMissing):
		fail(http.StatusServiceUnavailable, policy.SecretMissing, telemetry.BrokerSecretMissing)
	case err != nil:
		fail(http.StatusServiceUnavailable, policy.ProviderUnavailable, telemetry.BrokerProviderUnavailable)
	default:
		body, err := b.encodeResolution(result)
		if err != nil {
			fail(http.StatusServiceUnavailable, policy.ProviderUnavailable, telemetry.BrokerProviderUnavailable)
			return
		}
		defer clear(body)
		var receipt *startupReceipt
		if !isMaterialize {
			receipt = b.startupReceipt(result)
			if receipt != nil {
				w.Header().Set(policy.StartupHeader, receipt.receipt.String())
			}
		}
		if _, err := w.Write(body); err == nil {
			if receipt != nil {
				b.refresh.pending = receipt
			}
			if isMaterialize {
				b.liveDelivered(result, time.Now())
			}
			outcome = telemetry.BrokerSuccess
		}
	}
}

func (b *Binding) encodeResolution(result policy.Resolution) ([]byte, error) {
	result.Version, result.BindingID, result.Generation = policy.Version, b.id, b.generation
	body, err := json.Marshal(result)
	if err != nil || len(body) > maxResponseBytes {
		clear(body)
		return nil, ErrProviderResponse
	}
	return body, nil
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

func (b *Binding) resolve(ctx context.Context) (policy.Resolution, error) {
	values, err := b.resolveValues(ctx)
	if err != nil {
		return policy.Resolution{}, err
	}
	size := 0
	project := func(mapping map[string]string) (map[string]string, error) {
		out := make(map[string]string, len(mapping))
		for target, key := range mapping {
			value, found := values[key]
			if !found || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
				return nil, ErrSecretMissing
			}
			size += len(target) + len(value)
			if size > maxResponseBytes {
				return nil, ErrProviderResponse
			}
			out[target] = value
		}
		return out, nil
	}
	env, err := project(b.env)
	if err != nil {
		return policy.Resolution{}, err
	}
	files, err := project(b.files)
	if err != nil {
		return policy.Resolution{}, err
	}
	return policy.Resolution{Env: env, Files: files}, nil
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
	_ = json.NewEncoder(w).Encode(policy.ResolveFailure{Code: code})
}

func (b *Binding) resolveLive(ctx context.Context) (policy.Resolution, error) {
	var liveIDs []string
	liveTargets := make(map[string]string)
	for target, sel := range b.files {
		if b.fileActivations[target] == policy.ActivationLive {
			liveTargets[target] = sel
			liveIDs = append(liveIDs, sel)
		}
	}
	if len(liveTargets) == 0 {
		return policy.Resolution{Env: map[string]string{}}, nil
	}
	values, err := b.resolveSelection(ctx, liveIDs)
	if err != nil {
		return policy.Resolution{}, err
	}
	files := make(map[string]string, len(liveTargets))
	for target, sel := range liveTargets {
		val, ok := values[sel]
		if !ok || !utf8.ValidString(val) || strings.ContainsRune(val, 0) {
			return policy.Resolution{}, ErrProviderResponse
		}
		files[target] = val
	}
	return policy.Resolution{Env: map[string]string{}, Files: files}, nil
}

package broker

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// resolveRegistry reads only the keys selected by the two projections.
// Disable the Workload cache for every requested pull, including retries.
func (r *Resolver) resolveRegistry(ctx context.Context, grant policy.RegistryGrant) (policy.RegistryCredentials, error) {
	if grant.Validate() != nil {
		return policy.RegistryCredentials{}, ErrProviderDenied
	}
	username, err := grant.Username.Plan()
	if err != nil {
		return policy.RegistryCredentials{}, ErrProviderResponse
	}
	password, err := grant.Password.Plan()
	if err != nil {
		return policy.RegistryCredentials{}, ErrProviderResponse
	}
	selected := make(map[string]bool)
	for _, plan := range []policy.ProjectionPlan{username, password} {
		for _, key := range plan.Keys {
			selected[key] = true
		}
	}
	source := grant.Username.Source
	if source.Doppler != nil {
		online := *source.Doppler
		online.MaxAge = 0
		source.Doppler = &online
	}
	values, err := r.readSource(ctx, source, slices.Sorted(maps.Keys(selected)))
	if err != nil {
		return policy.RegistryCredentials{}, err
	}
	user, userErr := username.Render(values)
	pass, passErr := password.Render(values)
	if userErr != nil || passErr != nil || strings.TrimSpace(user) == "" || strings.TrimSpace(pass) == "" ||
		len(user)+len(pass) > maxResponseBytes {
		return policy.RegistryCredentials{}, ErrProviderResponse
	}
	return policy.RegistryCredentials{Username: user, Password: pass}, nil
}

// RegistryHandler is mounted only on a management listener. authorize is
// evaluated before and after the provider read against current broker policy.
func (r *Resolver) RegistryHandler(authorize func(policy.RegistryRequest) (policy.RegistryGrant, bool)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		if req.Method != http.MethodPost || req.URL.Path != policy.RegistryPath || req.URL.RawQuery != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 4096))
		var request policy.RegistryRequest
		if err != nil || policy.DecodeStrict(raw, &request) != nil || !request.Revision.Valid() {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		grant, allowed := authorize(request)
		if !allowed || grant.Target != request.Target {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if request.AuthorizeOnly {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !r.limiter.Allow() || !acquire(r.slots) {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		defer func() { <-r.slots }()
		ctx, cancel := context.WithTimeout(req.Context(), resolveTimeout)
		defer cancel()
		credentials, err := r.resolveRegistry(ctx, grant)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if _, allowed := authorize(request); !allowed {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if ctx.Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(bodyReadTimeout))
		_ = json.NewEncoder(w).Encode(credentials)
	})
}

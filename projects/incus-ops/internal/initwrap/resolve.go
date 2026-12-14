package initwrap

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	startupBudget = 90 * time.Second
	connectBudget = 2 * time.Second
	requestBudget = 10 * time.Second
	maxRetryDelay = 2 * time.Second
)

func startupClient(contract Contract) *http.Client {
	// Restrict the transport to the mounted socket. The HTTP origin is only a
	// protocol placeholder. Neither ambient proxies nor redirects are used.
	dialer := net.Dialer{Timeout: connectBudget}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", contract.Socket)
		},
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 16 << 10,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   requestBudget,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func resolve(ctx context.Context, contract Contract) (policy.Resolution, error) {
	client := startupClient(contract)
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, startupBudget)
	defer cancel()
	for delay := 100 * time.Millisecond; ; delay = min(delay*2, maxRetryDelay) {
		values, err := attempt(ctx, client, contract)
		if !errors.Is(err, ErrUnavailable) {
			return values, err
		}
		backoff := delay/2 + time.Duration(rand.Int64N(int64(delay/2)))
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return policy.Resolution{}, ErrUnavailable
		case <-timer.C:
		}
	}
}

func attempt(ctx context.Context, client *http.Client, contract Contract) (policy.Resolution, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+policy.ResolvePath, strings.NewReader("{}"))
	if err != nil {
		return policy.Resolution{}, ErrProtocol
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return policy.Resolution{}, ErrContract
		}
		return policy.Resolution{}, ErrUnavailable
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return policy.Resolution{}, classifyFailure(response)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, policy.MaxResolutionBody+1))
	if err != nil {
		return policy.Resolution{}, ErrUnavailable
	}
	defer clear(raw)
	result, err := policy.DecodeResolution(raw)
	if err != nil || result.Version != contract.Version || result.BindingID != contract.BindingID ||
		result.Generation < contract.MinGeneration || len(result.Env) != len(contract.ExpectedEnv) || len(result.Files) != len(contract.ExpectedFiles) {
		return policy.Resolution{}, ErrProtocol
	}
	for _, name := range contract.ExpectedEnv {
		value, found := result.Env[name]
		if !found || len(name)+1+len(value) >= maxExecString || strings.ContainsRune(value, 0) {
			return policy.Resolution{}, ErrProtocol
		}
	}
	for _, target := range contract.ExpectedFiles {
		value, found := result.Files[target]
		if !found || len(value) >= maxExecString || strings.ContainsRune(value, 0) {
			return policy.Resolution{}, ErrProtocol
		}
	}
	result.StartupReceipt = response.Header.Get(policy.StartupHeader)
	return result, nil
}

// A failed confirmation leaves the refresh baseline unknown while the
// workload may continue with the already validated startup values.
func confirmStartup(ctx context.Context, contract Contract, receipt string) {
	reportStartup(ctx, contract, policy.ConfirmPath, receipt)
}

func failStartup(ctx context.Context, contract Contract, receipt string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	reportStartup(ctx, contract, policy.StartupFailedPath, receipt)
}

func reportStartup(ctx context.Context, contract Contract, path, receipt string) {
	if receipt == "" {
		return
	}
	client := startupClient(contract)
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+path, strings.NewReader("{}"))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(policy.StartupHeader, receipt)
	if response, err := client.Do(req); err == nil {
		_ = response.Body.Close()
	}
}

func classifyFailure(response *http.Response) error {
	if response.StatusCode != http.StatusServiceUnavailable && response.StatusCode != http.StatusTooManyRequests {
		return ErrProtocol
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 1025))
	if err != nil {
		return ErrUnavailable
	}
	var failure policy.ResolveFailure
	if len(data) > 1024 || policy.DecodeStrict(data, &failure) != nil {
		return ErrProtocol
	}
	switch {
	case response.StatusCode == http.StatusTooManyRequests && failure.Code == policy.RateLimited:
		return ErrUnavailable
	case response.StatusCode == http.StatusServiceUnavailable &&
		(failure.Code == policy.ProviderUnavailable || failure.Code == policy.PolicyUnavailable):
		return ErrUnavailable
	default:
		return ErrProtocol
	}
}

func resolveMaterialize(ctx context.Context, contract Contract) (policy.Resolution, error) {
	client := startupClient(contract)
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+policy.MaterializePath, strings.NewReader("{}"))
	if err != nil {
		return policy.Resolution{}, ErrProtocol
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return policy.Resolution{}, ErrContract
		}
		return policy.Resolution{}, ErrUnavailable
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return policy.Resolution{}, classifyFailure(response)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, policy.MaxResolutionBody+1))
	if err != nil {
		return policy.Resolution{}, ErrUnavailable
	}
	defer clear(raw)
	result, err := policy.DecodeResolution(raw)
	if err != nil || result.Version != contract.Version || result.BindingID != contract.BindingID ||
		result.Generation < contract.MinGeneration || len(result.Env) != 0 || len(result.Files) != len(contract.LiveFiles) {
		return policy.Resolution{}, ErrProtocol
	}
	for _, target := range contract.LiveFiles {
		value, found := result.Files[target]
		if !found || len(value) >= maxExecString || strings.ContainsRune(value, 0) {
			return policy.Resolution{}, ErrProtocol
		}
	}
	return result, nil
}

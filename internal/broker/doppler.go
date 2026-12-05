package broker

//go:generate go run ./dopplergen ../../third_party/eso-doppler/client/client.go

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	strictjson "sigs.k8s.io/json"

	dopplerclient "github.com/external-secrets/external-secrets/providers/v1/doppler/client"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	dopplerEndpoint   = "https://api.doppler.com"
	maxResponseBytes  = policy.MaxResolutionBody
	maxSelectionBytes = 8 << 10
	providerTimeout   = 8 * time.Second
)

var (
	serviceToken        = regexp.MustCompile(`^dp\.st\.(?:[a-z0-9_-]{2,35}\.)?[a-zA-Z0-9]{40,44}$`)
	errCredential       = errors.New("Doppler service token file invalid or unreadable")
	errInvalidSelection = errors.New("invalid secret selection")

	ErrProviderDenied      = errors.New("provider denied the request")
	ErrProviderUnavailable = errors.New("provider unavailable")
	ErrProviderTransient   = fmt.Errorf("transient provider outage: %w", ErrProviderUnavailable)
	ErrProviderRateLimited = errors.New("provider rate limited the request")
	ErrProviderResponse    = errors.New("invalid provider response")
	ErrSecretMissing       = errors.New("required secret missing")
)

// Provider resolves only the requested keys and must honor context cancellation.
type Provider interface {
	Resolve(context.Context, []string) (map[string]string, error)
}

// Doppler reads one config using a scoped service token.
type Doppler struct {
	client   *http.Client
	endpoint string
	token    string
	project  string
	config   string
}

// OpenDoppler loads the service token from a private regular file.
func OpenDoppler(path string) (*Doppler, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errCredential
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errCredential
	}
	defer func() { _ = file.Close() }()

	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Mode().Perm()&0o077 != 0 {
		return nil, errCredential
	}
	raw, err := io.ReadAll(io.LimitReader(file, 1025))
	if err != nil || len(raw) > 1024 {
		return nil, errCredential
	}
	token := strings.TrimSpace(string(raw))
	clear(raw)
	if !serviceToken.MatchString(token) {
		return nil, errCredential
	}
	return newDoppler(dopplerEndpoint, token, &http.Transport{ForceAttemptHTTP2: true}), nil
}

func newDoppler(endpoint, token string, transport http.RoundTripper) *Doppler {
	return &Doppler{
		endpoint: endpoint,
		token:    token,
		client: &http.Client{
			Transport: transport,
			Timeout:   providerTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func secretSelection(keys []string) ([]string, error) {
	if len(keys) == 0 || len(keys) > maxSelectionBytes {
		return nil, errInvalidSelection
	}
	selection := slices.Clone(keys)
	slices.Sort(selection)
	selection = slices.Compact(selection)
	size := 0
	for _, key := range selection {
		// In the query, each comma separator becomes %2C.
		size += len(key) + 3
		if size > maxSelectionBytes || !policy.ValidSecretKey(key) {
			return nil, errInvalidSelection
		}
	}
	return selection, nil
}

func (d *Doppler) Resolve(ctx context.Context, keys []string) (map[string]string, error) {
	selection, err := secretSelection(keys)
	if err != nil {
		return nil, err
	}
	decoded, err := d.download(ctx, selection)
	if err != nil {
		return nil, err
	}
	return selectSecrets(decoded, selection)
}

// download requests the entire configuration only when keys is nil.
func (d *Doppler) download(ctx context.Context, keys []string) (map[string]*string, error) {
	client, err := dopplerclient.NewDopplerClient(d.token, d.client, maxResponseBytes)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	if d.endpoint != dopplerEndpoint {
		if err := client.SetBaseURL(d.endpoint); err != nil {
			return nil, ErrProviderUnavailable
		}
	}
	response, err := client.GetSecrets(ctx, dopplerclient.SecretsRequest{
		Project: d.project,
		Config:  d.config,
		Format:  "json",
		Keys:    keys,
	})
	if err != nil {
		return nil, dopplerFailure(ctx, err)
	}
	if !response.Modified {
		return nil, ErrProviderUnavailable
	}
	defer clear(response.Body)
	return decodeSecrets(response.Body)
}

func dopplerFailure(ctx context.Context, err error) error {
	if errors.Is(err, dopplerclient.ErrResponseTooLarge) {
		return ErrProviderResponse
	}
	var apiError *dopplerclient.APIError
	if !errors.As(err, &apiError) {
		return ErrProviderUnavailable
	}
	switch apiError.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return ErrProviderDenied
	case http.StatusTooManyRequests:
		return ErrProviderRateLimited
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return ErrProviderTransient
	case 0:
		var networkError net.Error
		if ctx.Err() == nil && errors.As(err, &networkError) && networkError.Timeout() {
			return ErrProviderTransient
		}
	}
	return ErrProviderUnavailable
}

func decodeSecrets(raw []byte) (map[string]*string, error) {
	if !utf8.Valid(raw) || len(raw) > maxResponseBytes {
		return nil, ErrProviderResponse
	}
	var decoded map[string]*string
	strictErrs, err := strictjson.UnmarshalStrict(raw, &decoded, strictjson.DisallowDuplicateFields)
	if err != nil || len(strictErrs) > 0 || decoded == nil {
		return nil, ErrProviderResponse
	}
	return decoded, nil
}

func selectSecrets(decoded map[string]*string, keys []string) (map[string]string, error) {
	values := make(map[string]string, len(keys))
	for _, key := range keys {
		value := decoded[key]
		if value == nil || strings.ContainsRune(*value, 0) {
			return nil, ErrSecretMissing
		}
		values[key] = *value
	}
	return values, nil
}

package material

//go:generate go run ./dopplergen ../../third_party/eso-doppler/client/client.go

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	dopplerclient "github.com/external-secrets/external-secrets/providers/v1/doppler/client"
	strictjson "sigs.k8s.io/json"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	dopplerEndpoint        = "https://api.doppler.com"
	dopplerTimeout         = 8 * time.Second
	maxDopplerSelection    = 8 << 10
	maxDopplerResponseSize = policy.MaxResolutionBody
)

var dopplerServiceToken = regexp.MustCompile(`^dp\.st\.(?:[a-z0-9_-]{2,35}\.)?[a-zA-Z0-9]{40,44}$`)

// ValidDopplerServiceToken reports whether token has the expected scoped service-token format.
func ValidDopplerServiceToken(token string) bool { return dopplerServiceToken.MatchString(token) }

// dopplerAPI reads selected keys of one Doppler config with a scoped service
// token. It holds no token: the authority reads it from its private
// credentials root for every request.
type dopplerAPI struct {
	client   *http.Client
	endpoint string
}

// NewDopplerReader returns the DopplerReader that talks to the Doppler API.
func NewDopplerReader() DopplerReader {
	return &dopplerAPI{endpoint: dopplerEndpoint, client: &http.Client{
		Transport: &http.Transport{ForceAttemptHTTP2: true},
		Timeout:   dopplerTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

func (d *dopplerAPI) Resolve(ctx context.Context, project, config, token string, keys []string) (map[string]string, error) {
	if !ValidDopplerServiceToken(token) {
		return nil, ErrSourceDenied
	}
	selection := slices.Clone(keys)
	slices.Sort(selection)
	selection = slices.Compact(selection)
	size := 0
	for _, key := range selection {
		// In the query, each comma separator becomes %2C.
		size += len(key) + 3
		if !policy.ValidSecretKey(key) || size > maxDopplerSelection {
			return nil, ErrInvalidProjection
		}
	}
	if len(selection) == 0 {
		return nil, ErrInvalidProjection
	}
	client, err := dopplerclient.NewDopplerClient(token, d.client, maxDopplerResponseSize)
	if err != nil {
		return nil, ErrSourceUnavailable
	}
	if d.endpoint != dopplerEndpoint {
		if err := client.SetBaseURL(d.endpoint); err != nil {
			return nil, ErrSourceUnavailable
		}
	}
	response, err := client.GetSecrets(ctx, dopplerclient.SecretsRequest{Project: project, Config: config, Format: "json", Keys: selection})
	if err != nil {
		return nil, dopplerFailure(err)
	}
	if !response.Modified {
		return nil, ErrSourceUnavailable
	}
	defer clear(response.Body)
	if !utf8.Valid(response.Body) || len(response.Body) > maxDopplerResponseSize {
		return nil, ErrSourceUnavailable
	}
	var decoded map[string]*string
	if strictErrs, err := strictjson.UnmarshalStrict(response.Body, &decoded, strictjson.DisallowDuplicateFields); err != nil || len(strictErrs) > 0 || decoded == nil {
		return nil, ErrSourceUnavailable
	}
	values := make(map[string]string, len(selection))
	for _, key := range selection {
		value := decoded[key]
		if value == nil || strings.ContainsRune(*value, 0) {
			return nil, ErrSourceMissing
		}
		values[key] = *value
	}
	return values, nil
}

// dopplerFailure separates an explicit denial, which fences the binding, from
// everything else, which keeps the last generation usable within its
// freshness: outages, rate limiting, timeouts and oversized responses.
func dopplerFailure(err error) error {
	var apiError *dopplerclient.APIError
	if errors.As(err, &apiError) {
		switch apiError.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return ErrSourceDenied
		}
	}
	return ErrSourceUnavailable
}

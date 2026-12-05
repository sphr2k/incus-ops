package policy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"time"
)

var ErrRegistryCredentials = errors.New("registry authorization unavailable")

// ResolveRegistryCredentials uses only the broker's private Unix listener.
func ResolveRegistryCredentials(ctx context.Context, directory string, request RegistryRequest) (RegistryCredentials, error) {
	request.AuthorizeOnly = false
	response, err := registryRequest(ctx, directory, request)
	if err != nil {
		return RegistryCredentials{}, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return RegistryCredentials{}, ErrRegistryCredentials
	}
	// The JSON envelope can escape each byte as six bytes.
	const maxSize = 6*MaxResolutionBody + 256
	body, err := io.ReadAll(io.LimitReader(response.Body, maxSize+1))
	defer clear(body)
	var result RegistryCredentials
	if err != nil || len(body) > maxSize || DecodeStrict(body, &result) != nil ||
		result.Username == "" || result.Password == "" || len(result.Username)+len(result.Password) > MaxResolutionBody {
		return RegistryCredentials{}, ErrRegistryCredentials
	}
	return result, nil
}

// CheckRegistryAuthorization revalidates reuse without fetching a credential.
func CheckRegistryAuthorization(ctx context.Context, directory string, request RegistryRequest) error {
	request.AuthorizeOnly = true
	response, err := registryRequest(ctx, directory, request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusNoContent {
		return ErrRegistryCredentials
	}
	return nil
}

func registryRequest(ctx context.Context, directory string, request RegistryRequest) (*http.Response, error) {
	if !filepath.IsAbs(directory) || !request.Revision.Valid() || !request.Target.valid() {
		return nil, ErrRegistryCredentials
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return nil, ErrRegistryCredentials
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://broker"+RegistryPath, bytes.NewReader(raw))
	if err != nil {
		return nil, ErrRegistryCredentials
	}
	req.Header.Set("Content-Type", "application/json")
	socket := filepath.Join(directory, RegistrySocket)
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Do(req)
	if err != nil {
		return nil, ErrRegistryCredentials
	}
	return response, nil
}

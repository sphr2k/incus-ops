package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/oauth2"

	"github.com/sphr2k/incus-ops/internal/controlapi"
)

const (
	authTypeTLS  = "tls"
	authTypeOIDC = "oidc"
	confEnv      = "INCUS_OPS_CONF"
	tokenEnv     = "INCUS_OPS_TOKEN"
)

// oidcHTTPClient performs OIDC discovery and token requests.
var oidcHTTPClient = http.DefaultClient

var remoteName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// remoteConfig is the operator's local remote store, like the Incus CLI's.
type remoteConfig struct {
	DefaultRemote string                 `json:"defaultRemote,omitempty"`
	Remotes       map[string]remoteEntry `json:"remotes"`
}

type remoteEntry struct {
	URL        string        `json:"url"`
	AuthType   string        `json:"authType"`
	ServerPin  string        `json:"serverPin"`
	ClientCert string        `json:"clientCert,omitempty"`
	ClientKey  string        `json:"clientKey,omitempty"`
	OIDC       *oidcSettings `json:"oidc,omitempty"`
}

type oidcSettings struct {
	Issuer   string   `json:"issuer"`
	ClientID string   `json:"clientID"`
	Audience string   `json:"audience,omitempty"`
	Scopes   []string `json:"scopes,omitempty"`
}

// configDir returns $INCUS_OPS_CONF or ~/.config/incus-ops.
func configDir() (string, error) {
	if dir := os.Getenv(confEnv); dir != "" {
		return dir, nil
	}
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "incus-ops"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "incus-ops"), nil
}

func loadRemotes() (remoteConfig, string, error) {
	dir, err := configDir()
	if err != nil {
		return remoteConfig{}, "", err
	}
	config := remoteConfig{Remotes: map[string]remoteEntry{}}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return config, dir, nil
	}
	if err != nil {
		return remoteConfig{}, "", err
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return remoteConfig{}, "", fmt.Errorf("invalid remote configuration %s: %w", filepath.Join(dir, "config.json"), err)
	}
	if config.Remotes == nil {
		config.Remotes = map[string]remoteEntry{}
	}
	return config, dir, nil
}

func saveRemotes(config remoteConfig, dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFile(filepath.Join(dir, "config.json"), append(data, '\n'))
}

func writePrivateFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// cachedToken keeps the OIDC tokens of one remote. The file is private.
type cachedToken struct {
	AccessToken  string    `json:"accessToken"`
	RefreshToken string    `json:"refreshToken,omitempty"`
	Expiry       time.Time `json:"expiry,omitzero"`
	IDToken      string    `json:"idToken,omitempty"`
}

func tokenPath(dir, remote string) string {
	return filepath.Join(dir, "oidctokens", remote+".json")
}

func loadToken(dir, remote string) (cachedToken, error) {
	data, err := os.ReadFile(tokenPath(dir, remote))
	if err != nil {
		return cachedToken{}, err
	}
	var token cachedToken
	return token, json.Unmarshal(data, &token)
}

func saveToken(dir, remote string, token cachedToken) error {
	if err := os.MkdirAll(filepath.Join(dir, "oidctokens"), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(token)
	if err != nil {
		return err
	}
	return writePrivateFile(tokenPath(dir, remote), data)
}

// bearerFor returns the token the API verifies: the ID token, whose audience
// is the client, or the access token when the issuer returns no ID token.
func (t cachedToken) bearer() string {
	if t.IDToken != "" {
		return t.IDToken
	}
	return t.AccessToken
}

// tokenExpiry reads exp from a JWT without verifying it; the server verifies.
func tokenExpiry(raw string) time.Time {
	token, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.RS256, jose.RS384, jose.RS512, jose.PS256, jose.ES256, jose.ES384, jose.ES512, jose.EdDSA})
	if err != nil {
		return time.Time{}
	}
	var claims jwt.Claims
	if token.UnsafeClaimsWithoutVerification(&claims) != nil || claims.Expiry == nil {
		return time.Time{}
	}
	return claims.Expiry.Time()
}

type oidcEndpoints struct {
	Issuer              string `json:"issuer"`
	Token               string `json:"token_endpoint"`
	DeviceAuthorization string `json:"device_authorization_endpoint"`
}

func discoverOIDC(ctx context.Context, issuer string) (oidcEndpoints, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return oidcEndpoints{}, err
	}
	resp, err := oidcHTTPClient.Do(req)
	if err != nil {
		return oidcEndpoints{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return oidcEndpoints{}, fmt.Errorf("OIDC discovery returned HTTP %d", resp.StatusCode)
	}
	var endpoints oidcEndpoints
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&endpoints); err != nil {
		return oidcEndpoints{}, err
	}
	if endpoints.Issuer != issuer || !strings.HasPrefix(endpoints.Token, "https://") || !strings.HasPrefix(endpoints.DeviceAuthorization, "https://") {
		return oidcEndpoints{}, errors.New("OIDC issuer does not offer the device authorization grant")
	}
	return endpoints, nil
}

func oauthConfig(settings oidcSettings, endpoints oidcEndpoints) *oauth2.Config {
	scopes := settings.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "email", "profile", "groups", "offline_access"}
	}
	return &oauth2.Config{
		ClientID: settings.ClientID,
		Endpoint: oauth2.Endpoint{TokenURL: endpoints.Token, DeviceAuthURL: endpoints.DeviceAuthorization, AuthStyle: oauth2.AuthStyleInParams},
		Scopes:   scopes,
	}
}

func fromOAuth(token *oauth2.Token) cachedToken {
	result := cachedToken{AccessToken: token.AccessToken, RefreshToken: token.RefreshToken, Expiry: token.Expiry}
	if id, ok := token.Extra("id_token").(string); ok {
		result.IDToken = id
	}
	return result
}

// deviceLogin runs the RFC 8628 device authorization grant and caches the
// tokens. Instructions go to w; the user completes the login in a browser.
func deviceLogin(ctx context.Context, w io.Writer, dir, remote string, settings oidcSettings) (cachedToken, error) {
	ctx = context.WithValue(ctx, oauth2.HTTPClient, oidcHTTPClient)
	endpoints, err := discoverOIDC(ctx, settings.Issuer)
	if err != nil {
		return cachedToken{}, err
	}
	config := oauthConfig(settings, endpoints)
	auth, err := config.DeviceAuth(ctx)
	if err != nil {
		return cachedToken{}, fmt.Errorf("device authorization failed: %w", err)
	}
	if auth.VerificationURIComplete != "" {
		_, _ = fmt.Fprintf(w, "Open %s to sign in (code %s).\n", auth.VerificationURIComplete, auth.UserCode)
	} else {
		_, _ = fmt.Fprintf(w, "Open %s and enter the code %s.\n", auth.VerificationURI, auth.UserCode)
	}
	token, err := config.DeviceAccessToken(ctx, auth)
	if err != nil {
		return cachedToken{}, fmt.Errorf("device login did not complete: %w", err)
	}
	cached := fromOAuth(token)
	if cached.bearer() == "" {
		return cachedToken{}, errors.New("issuer returned no token")
	}
	return cached, saveToken(dir, remote, cached)
}

// oidcTokenSource returns the cached token, refreshing it when it expires.
// Without a usable refresh token it fails and asks for a new login.
func oidcTokenSource(dir, remote string, settings oidcSettings) controlapi.TokenSource {
	return func(ctx context.Context) (string, error) {
		cached, err := loadToken(dir, remote)
		if err != nil {
			return "", fmt.Errorf("no OIDC login for remote %q; run: incus-ops remote login %s", remote, remote)
		}
		if exp := tokenExpiry(cached.bearer()); !exp.IsZero() && time.Until(exp) > 30*time.Second {
			return cached.bearer(), nil
		}
		if cached.RefreshToken == "" {
			return "", fmt.Errorf("OIDC login for remote %q expired; run: incus-ops remote login %s", remote, remote)
		}
		ctx = context.WithValue(ctx, oauth2.HTTPClient, oidcHTTPClient)
		endpoints, err := discoverOIDC(ctx, settings.Issuer)
		if err != nil {
			return "", err
		}
		source := oauthConfig(settings, endpoints).TokenSource(ctx, &oauth2.Token{RefreshToken: cached.RefreshToken, Expiry: time.Unix(1, 0)})
		token, err := source.Token()
		if err != nil {
			return "", fmt.Errorf("OIDC refresh for remote %q failed; run: incus-ops remote login %s", remote, remote)
		}
		refreshed := fromOAuth(token)
		if refreshed.RefreshToken == "" {
			refreshed.RefreshToken = cached.RefreshToken
		}
		if err := saveToken(dir, remote, refreshed); err != nil {
			return "", err
		}
		return refreshed.bearer(), nil
	}
}

// githubActionsToken requests a short-lived workflow identity token for
// audience from the GitHub Actions runtime.
func githubActionsToken(audience string) controlapi.TokenSource {
	return func(ctx context.Context) (string, error) {
		requestURL, requestToken := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
		if requestURL == "" || requestToken == "" {
			return "", errors.New("GitHub Actions OIDC is unavailable; the job needs permissions: id-token: write")
		}
		u, err := url.Parse(requestURL)
		if err != nil || (u.Scheme != "https" && u.Hostname() != "127.0.0.1") {
			return "", errors.New("GitHub Actions OIDC request URL is invalid")
		}
		query := u.Query()
		query.Set("audience", audience)
		u.RawQuery = query.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "bearer "+requestToken)
		req.Header.Set("Accept", "application/json")
		resp, err := oidcHTTPClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("GitHub Actions OIDC request failed: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("GitHub Actions OIDC request returned HTTP %d", resp.StatusCode)
		}
		var body struct {
			Value string `json:"value"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body); err != nil || body.Value == "" {
			return "", errors.New("GitHub Actions OIDC response holds no token")
		}
		return body.Value, nil
	}
}

func staticToken(token string) controlapi.TokenSource {
	return func(context.Context) (string, error) { return token, nil }
}

func sortedRemotes(config remoteConfig) []string {
	names := make([]string, 0, len(config.Remotes))
	for name := range config.Remotes {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

package controlapi

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// Role is a fixed control API role. Admin includes Readonly.
type Role int

const (
	RoleNone Role = iota
	RoleReadonly
	RoleAdmin
)

func (r Role) String() string {
	switch r {
	case RoleReadonly:
		return manifest.ControlRoleReadonly
	case RoleAdmin:
		return manifest.ControlRoleAdmin
	default:
		return "none"
	}
}

func parseRole(value string) Role {
	switch value {
	case manifest.ControlRoleReadonly:
		return RoleReadonly
	case manifest.ControlRoleAdmin:
		return RoleAdmin
	default:
		return RoleNone
	}
}

// Principal is an authenticated caller. Subject never holds a credential.
type Principal struct {
	Method  string `json:"method"`
	Rule    string `json:"rule,omitempty"`
	Issuer  string `json:"issuer,omitempty"`
	Subject string `json:"subject,omitempty"`
	Role    Role   `json:"-"`
}

var (
	// ErrUnauthenticated covers missing, invalid, expired, unknown-issuer and
	// wrong-audience credentials and untrusted client certificates.
	ErrUnauthenticated = errors.New("unauthenticated")
	// ErrPermissionDenied covers valid identities that match no rule.
	ErrPermissionDenied = errors.New("permission denied")
)

var signatureAlgorithms = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512, jose.PS256, jose.PS384, jose.PS512, jose.ES256, jose.ES384, jose.ES512, jose.EdDSA,
}

const (
	maxTokenBytes = 16 << 10
	maxJWKSBytes  = 1 << 20
	jwksTTL       = 15 * time.Minute
	jwksRetry     = 30 * time.Second
	jwksStaleMax  = 24 * time.Hour
	clockLeeway   = 60 * time.Second
)

// Authenticator maps a request to a Principal. It fails closed.
type Authenticator struct {
	certificates map[string]manifest.ControlClientCertificate
	rules        []manifest.ControlOIDCRule
	keys         map[string]*keySet
	now          func() time.Time
}

// NewAuthenticator builds the trust rules of one validated spec. The HTTP
// client fetches issuer discovery documents and JWKS.
func NewAuthenticator(spec manifest.ControlAPISpec, client *http.Client) (*Authenticator, error) {
	if len(spec.OIDC) == 0 && len(spec.ClientCertificates) == 0 {
		return nil, errors.New("control API has no trust rules")
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	a := &Authenticator{
		certificates: make(map[string]manifest.ControlClientCertificate),
		keys:         make(map[string]*keySet),
		now:          time.Now,
	}
	for _, cert := range spec.ClientCertificates {
		if parseRole(cert.Role) == RoleNone || len(cert.Fingerprint) != 64 {
			return nil, errors.New("control API client certificate rule is invalid")
		}
		a.certificates[strings.ToLower(cert.Fingerprint)] = cert
	}
	for _, rule := range spec.OIDC {
		// Unrestricted rules would admit every token an issuer mints for the
		// audience. Validation rejects them; check again at the boundary.
		if parseRole(rule.Role) == RoleNone || rule.Issuer == "" || rule.Audience == "" || len(rule.Claims) == 0 {
			return nil, fmt.Errorf("control API OIDC rule %q is unrestricted or invalid", rule.Name)
		}
		for _, values := range rule.Claims {
			if len(values) == 0 {
				return nil, fmt.Errorf("control API OIDC rule %q is unrestricted or invalid", rule.Name)
			}
		}
		a.rules = append(a.rules, rule)
		id := rule.Issuer + "\x00" + rule.JWKSURL
		if a.keys[id] == nil {
			a.keys[id] = &keySet{issuer: rule.Issuer, url: rule.JWKSURL, client: client}
		}
	}
	return a, nil
}

// CertificateFingerprint returns the lowercase hex SHA-256 of a DER certificate.
func CertificateFingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// Authenticate checks a trusted client certificate first, then a bearer JWT.
func (a *Authenticator) Authenticate(ctx context.Context, state *tls.ConnectionState, header http.Header) (Principal, error) {
	if state != nil && len(state.PeerCertificates) > 0 {
		fingerprint := CertificateFingerprint(state.PeerCertificates[0].Raw)
		if cert, ok := a.certificates[fingerprint]; ok && certificateCurrent(state, a.now()) {
			return Principal{Method: "mtls", Rule: cert.Name, Subject: fingerprint, Role: parseRole(cert.Role)}, nil
		}
	}
	raw, ok := bearer(header)
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	return a.verifyToken(ctx, raw)
}

func certificateCurrent(state *tls.ConnectionState, now time.Time) bool {
	leaf := state.PeerCertificates[0]
	return !now.Before(leaf.NotBefore) && !now.After(leaf.NotAfter)
}

func bearer(header http.Header) (string, bool) {
	values := header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, found := strings.Cut(values[0], " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	if token == "" || len(token) > maxTokenBytes {
		return "", false
	}
	return token, true
}

func (a *Authenticator) verifyToken(ctx context.Context, raw string) (Principal, error) {
	token, err := jwt.ParseSigned(raw, signatureAlgorithms)
	if err != nil || len(token.Headers) != 1 {
		return Principal{}, ErrUnauthenticated
	}
	var unverified jwt.Claims
	if err := token.UnsafeClaimsWithoutVerification(&unverified); err != nil || unverified.Issuer == "" {
		return Principal{}, ErrUnauthenticated
	}
	now := a.now()
	var (
		authenticated bool
		best          Principal
	)
	for id, keys := range a.keys {
		if keys.issuer != unverified.Issuer {
			continue
		}
		key, err := keys.lookup(ctx, token.Headers[0].KeyID, now)
		if err != nil {
			continue
		}
		var (
			std    jwt.Claims
			claims map[string]any
		)
		if err := token.Claims(key, &std, &claims); err != nil {
			continue
		}
		if std.Expiry == nil || std.ValidateWithLeeway(jwt.Expected{Issuer: keys.issuer, Time: now}, clockLeeway) != nil {
			continue
		}
		for _, rule := range a.rules {
			if rule.Issuer+"\x00"+rule.JWKSURL != id || !std.Audience.Contains(rule.Audience) {
				continue
			}
			authenticated = true
			if role := parseRole(rule.Role); role > best.Role && claimsMatch(rule.Claims, claims) {
				best = Principal{Method: "oidc", Rule: rule.Name, Issuer: rule.Issuer, Subject: std.Subject, Role: role}
			}
		}
	}
	switch {
	case !authenticated:
		return Principal{}, ErrUnauthenticated
	case best.Role == RoleNone:
		return Principal{Method: "oidc", Issuer: unverified.Issuer, Subject: unverified.Subject}, ErrPermissionDenied
	default:
		return best, nil
	}
}

// claimsMatch requires every rule claim. A string claim must equal an allowed
// value; an array claim must contain one.
func claimsMatch(rule map[string][]string, claims map[string]any) bool {
	for name, allowed := range rule {
		switch value := claims[name].(type) {
		case string:
			if !slices.Contains(allowed, value) {
				return false
			}
		case []any:
			found := false
			for _, item := range value {
				if text, ok := item.(string); ok && slices.Contains(allowed, text) {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// keySet caches one issuer's verification keys. A fetch failure keeps the
// last good keys for a bounded time and never blocks other requests long.
type keySet struct {
	issuer string
	url    string
	client *http.Client

	mu        sync.Mutex
	keys      jose.JSONWebKeySet
	fetched   time.Time
	attempted time.Time
}

func (k *keySet) lookup(ctx context.Context, kid string, now time.Time) (any, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if key, ok := k.find(kid); ok && now.Sub(k.fetched) < jwksTTL {
		return key, nil
	}
	if now.Sub(k.attempted) >= jwksRetry {
		k.attempted = now
		fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		set, err := k.fetch(fetchCtx)
		cancel()
		if err == nil {
			k.keys, k.fetched = set, now
		}
	}
	if now.Sub(k.fetched) > jwksStaleMax {
		return nil, errors.New("issuer keys are unavailable")
	}
	if key, ok := k.find(kid); ok {
		return key, nil
	}
	return nil, errors.New("signing key is unknown")
}

func (k *keySet) find(kid string) (any, bool) {
	var candidates []jose.JSONWebKey
	if kid != "" {
		candidates = k.keys.Key(kid)
	} else if len(k.keys.Keys) == 1 {
		candidates = k.keys.Keys
	}
	for _, key := range candidates {
		if key.Use == "" || key.Use == "sig" {
			return key.Key, true
		}
	}
	return nil, false
}

func (k *keySet) fetch(ctx context.Context) (jose.JSONWebKeySet, error) {
	target := k.url
	if target == "" {
		var discovery struct {
			Issuer  string `json:"issuer"`
			JWKSURI string `json:"jwks_uri"`
		}
		if err := k.getJSON(ctx, strings.TrimSuffix(k.issuer, "/")+"/.well-known/openid-configuration", &discovery); err != nil {
			return jose.JSONWebKeySet{}, err
		}
		if discovery.Issuer != k.issuer || !strings.HasPrefix(discovery.JWKSURI, "https://") {
			return jose.JSONWebKeySet{}, errors.New("issuer discovery does not match")
		}
		target = discovery.JWKSURI
	}
	var set jose.JSONWebKeySet
	if err := k.getJSON(ctx, target, &set); err != nil {
		return jose.JSONWebKeySet{}, err
	}
	if len(set.Keys) == 0 {
		return jose.JSONWebKeySet{}, errors.New("issuer published no keys")
	}
	for _, key := range set.Keys {
		if !key.IsPublic() {
			return jose.JSONWebKeySet{}, errors.New("issuer published a private key")
		}
	}
	return set, nil
}

func (k *keySet) getJSON(ctx context.Context, url string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := k.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("issuer returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes+1))
	if err != nil || len(data) > maxJWKSBytes {
		return errors.New("issuer response is unavailable or too large")
	}
	return json.Unmarshal(data, target)
}

// DeviceLogin is the OIDC issuer a CLI uses for the device authorization
// grant, advertised on Unauthenticated responses like native Incus does.
type DeviceLogin struct {
	Issuer   string
	ClientID string
	Audience string
}

// DeviceLogins lists the rules that advertise a device login client.
func DeviceLogins(spec manifest.ControlAPISpec) []DeviceLogin {
	var result []DeviceLogin
	for _, rule := range spec.OIDC {
		if rule.DeviceClientID != "" {
			result = append(result, DeviceLogin{Issuer: rule.Issuer, ClientID: rule.DeviceClientID, Audience: rule.Audience})
		}
	}
	return result
}

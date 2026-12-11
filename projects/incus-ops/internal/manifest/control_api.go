package manifest

import (
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Control API roles. Admin includes every readonly method.
const (
	ControlRoleReadonly = "readonly"
	ControlRoleAdmin    = "admin"
)

const (
	DefaultControlAPIPort = 8443
	maxControlRules       = 32
	maxClaimValues        = 32
)

var (
	certificateFingerprint = regexp.MustCompile(`^[a-f0-9]{64}$`)
	claimName              = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.:-]{0,63}$`)
)

// ControlAPISpec enables the authenticated operator control API on the
// reconciler. Every value is public trust configuration; the listener's
// private key never leaves the reconciler.
type ControlAPISpec struct {
	Port               int                        `json:"port,omitempty"`
	OIDC               []ControlOIDCRule          `json:"oidc,omitempty"`
	ClientCertificates []ControlClientCertificate `json:"clientCertificates,omitempty"`
}

// ControlOIDCRule grants Role to a JWT signed by Issuer for Audience when
// every listed claim holds one of its allowed values.
type ControlOIDCRule struct {
	Name     string              `json:"name"`
	Issuer   string              `json:"issuer"`
	Audience string              `json:"audience"`
	Role     string              `json:"role"`
	Claims   map[string][]string `json:"claims"`
	// JWKSURL overrides discovery, for example to reach an issuer's keys
	// over a private network path.
	JWKSURL string `json:"jwksURL,omitempty"`
	// DeviceClientID advertises this issuer for the CLI device login.
	DeviceClientID string `json:"deviceClientID,omitempty"`
}

// ControlClientCertificate grants Role to a TLS client certificate whose
// DER encoding has this SHA-256 fingerprint, as `incus config trust list`
// prints it.
type ControlClientCertificate struct {
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	Role        string `json:"role"`
}

// ListenPort returns the effective TCP port.
func (spec ControlAPISpec) ListenPort() int {
	if spec.Port == 0 {
		return DefaultControlAPIPort
	}
	return spec.Port
}

func validControlRole(role string) bool {
	return role == ControlRoleReadonly || role == ControlRoleAdmin
}

func validIssuerURL(raw string, allowHTTP bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Scheme == "https" || (allowHTTP && u.Scheme == "http")
}

func (spec *ControlAPISpec) normalize() error {
	if spec.Port != 0 && (spec.Port < 1024 || spec.Port > 65535) {
		return errors.New("control API port must be between 1024 and 65535")
	}
	if len(spec.OIDC) == 0 && len(spec.ClientCertificates) == 0 {
		return errors.New("control API requires at least one OIDC rule or client certificate")
	}
	if len(spec.OIDC) > maxControlRules || len(spec.ClientCertificates) > maxControlRules {
		return errors.New("too many control API trust rules")
	}
	names := make(map[string]bool)
	for i := range spec.OIDC {
		rule := &spec.OIDC[i]
		if !validName(rule.Name) || names[rule.Name] {
			return errors.New("control API OIDC rules need distinct valid names")
		}
		names[rule.Name] = true
		if !validIssuerURL(rule.Issuer, false) || strings.TrimSpace(rule.Audience) == "" || len(rule.Audience) > 256 {
			return errors.New("control API OIDC rule " + rule.Name + " requires an HTTPS issuer and an audience")
		}
		if !validControlRole(rule.Role) {
			return errors.New("control API OIDC rule " + rule.Name + " has an unknown role")
		}
		if rule.JWKSURL != "" && !validIssuerURL(rule.JWKSURL, true) {
			return errors.New("control API OIDC rule " + rule.Name + " has an invalid jwksURL")
		}
		if rule.DeviceClientID != "" && (len(rule.DeviceClientID) > 128 || strings.ContainsAny(rule.DeviceClientID, " \t\r\n")) {
			return errors.New("control API OIDC rule " + rule.Name + " has an invalid deviceClientID")
		}
		// An issuer and audience alone admit every token the issuer mints
		// for that audience, for example every GitHub repository's workflow.
		if len(rule.Claims) == 0 {
			return errors.New("control API OIDC rule " + rule.Name + " must restrict at least one claim")
		}
		for claim, values := range rule.Claims {
			if !claimName.MatchString(claim) || claim == "iss" || claim == "aud" || claim == "exp" || claim == "nbf" || claim == "iat" {
				return errors.New("control API OIDC rule " + rule.Name + " has an invalid claim name")
			}
			if len(values) == 0 || len(values) > maxClaimValues {
				return errors.New("control API OIDC rule " + rule.Name + " needs allowed values for every claim")
			}
			for _, value := range values {
				if strings.TrimSpace(value) == "" || value == "*" || len(value) > 512 {
					return errors.New("control API OIDC rule " + rule.Name + " has an empty or wildcard claim value")
				}
			}
			slices.Sort(values)
			rule.Claims[claim] = slices.Compact(values)
		}
	}
	fingerprints := make(map[string]bool)
	for i := range spec.ClientCertificates {
		cert := &spec.ClientCertificates[i]
		cert.Fingerprint = strings.ToLower(cert.Fingerprint)
		if !validName(cert.Name) || names[cert.Name] {
			return errors.New("control API client certificates need distinct valid names")
		}
		names[cert.Name] = true
		if !certificateFingerprint.MatchString(cert.Fingerprint) || fingerprints[cert.Fingerprint] {
			return errors.New("control API client certificate " + cert.Name + " needs a distinct SHA-256 fingerprint")
		}
		fingerprints[cert.Fingerprint] = true
		if !validControlRole(cert.Role) {
			return errors.New("control API client certificate " + cert.Name + " has an unknown role")
		}
	}
	return nil
}

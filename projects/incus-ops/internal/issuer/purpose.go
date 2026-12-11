package issuer

import (
	"net/url"
	"slices"
	"strings"
)

// Purpose separates issuers that relying parties must not confuse. Each
// purpose has its own CA, directory and trust bundle, and its intermediate
// carries name constraints that bound what that trust bundle can vouch for.
type Purpose string

const (
	// PurposeGeneral issues certificates for internal consumers that are
	// not broker control. Its CA can never vouch for the reserved control
	// identity space.
	PurposeGeneral Purpose = "general"
	// PurposeControl issues the broker control identities of ADR-020 and
	// nothing else: every leaf carries exactly one URI SAN in the reserved
	// control identity space.
	PurposeControl Purpose = "control"
)

// The reserved control identity space: incus-ops://control/... URI SANs.
// brokercontrol's PeerIdentity URIs live here.
const (
	ControlURIScheme = "incus-ops"
	ControlURIHost   = "control"
)

func (p Purpose) valid() bool { return p == PurposeGeneral || p == PurposeControl }

// constraints are the X.509 name constraints of the purpose's intermediate.
type constraints struct {
	permittedURIDomains []string
	excludedURIDomains  []string
}

func (p Purpose) constraints() constraints {
	if p == PurposeControl {
		return constraints{permittedURIDomains: []string{ControlURIHost}}
	}
	return constraints{excludedURIDomains: []string{ControlURIHost}}
}

func (c constraints) equalTo(permitted, excluded []string) bool {
	return slices.Equal(c.permittedURIDomains, permitted) && slices.Equal(c.excludedURIDomains, excluded)
}

// controlURI reports whether u lies in the reserved control identity space,
// under any scheme: name constraints match the host only.
func controlURI(u *url.URL) bool {
	return u.Scheme == ControlURIScheme || strings.EqualFold(u.Hostname(), ControlURIHost)
}

// allowsURIs enforces the reserved identity space before signing, so a
// request fails with a clear error instead of producing a leaf that the
// intermediate's constraints would reject.
func (p Purpose) allowsURIs(uris []*url.URL) bool {
	if p == PurposeControl {
		return len(uris) == 1 && uris[0].Scheme == ControlURIScheme && uris[0].Host == ControlURIHost && uris[0].Path != ""
	}
	for _, u := range uris {
		if controlURI(u) {
			return false
		}
	}
	return true
}

// validDNSName accepts a plain host name: no wildcard, no trailing dot,
// labels of letters, digits and inner hyphens.
func validDNSName(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !dnsLabelRune(r) {
				return false
			}
		}
	}
	return true
}

func dnsLabelRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-'
}

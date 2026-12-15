package manifest

import (
	"errors"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// DNSPublication publishes one hostname through a provider in the same project.
type DNSPublication struct {
	Hostname    string         `json:"hostname"`
	ProviderRef NamedReference `json:"providerRef"`
}

// ValidDNSName accepts canonical ASCII DNS names without wildcards or a trailing dot.
func ValidDNSName(name string) bool {
	if len(name) > 253 || !strings.Contains(name, ".") || name != strings.ToLower(name) {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' ||
			strings.ContainsFunc(label, func(r rune) bool {
				return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-'
			}) {
			return false
		}
	}
	return true
}

// ValidCertificateDNSName accepts canonical ASCII DNS names or explicit single-label wildcards (*.example.test).
func ValidCertificateDNSName(name string) bool {
	if base, ok := strings.CutPrefix(name, "*."); ok {
		return ValidDNSName(base)
	}
	return ValidDNSName(name)
}

// DNSNameWithin matches a domain and its subdomains on a DNS label boundary.
func DNSNameWithin(name, domain string) bool {
	return name == domain || strings.HasSuffix(name, "."+domain)
}

type DNSProvider = Object[DNSProviderSpec]

type DNSProviderSpec struct {
	Type           string             `json:"type"`
	AllowedDomains []string           `json:"allowedDomains"`
	Cloudflare     *CloudflareDNSSpec `json:"cloudflare,omitempty"`
}

type CloudflareDNSSpec struct {
	ZoneID   string          `json:"zoneID"`
	Zone     string          `json:"zone"`
	Target   string          `json:"target,omitempty"`
	Owner    string          `json:"owner,omitempty"`
	TokenRef DirectSecretRef `json:"tokenRef"`
}

var cloudflareZoneID = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (spec DNSProviderSpec) normalize() error {
	cf := spec.Cloudflare
	if spec.Type != "cloudflare" || cf == nil || !cloudflareZoneID.MatchString(cf.ZoneID) ||
		!ValidDNSName(cf.Zone) || !cf.TokenRef.valid() {
		return errors.New("invalid Cloudflare DNS provider scope or token reference")
	}
	if cf.Owner != "" && !validName(cf.Owner) {
		return errors.New("invalid Cloudflare DNS provider owner")
	}
	if len(spec.AllowedDomains) == 0 {
		return errors.New("DNSProvider requires at least one allowed domain")
	}
	slices.Sort(spec.AllowedDomains)
	for index, domain := range spec.AllowedDomains {
		if !ValidDNSName(domain) || !DNSNameWithin(domain, cf.Zone) ||
			(index > 0 && spec.AllowedDomains[index-1] == domain) {
			return errors.New("DNSProvider allowed domains must be unique canonical names in its zone")
		}
	}
	if cf.Target != "" {
		if ip, err := netip.ParseAddr(cf.Target); err == nil {
			if ip.Zone() != "" || ip.Is4In6() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
				return errors.New("DNS target must be an unscoped public ingress IP or hostname")
			}
		} else if !ValidDNSName(cf.Target) {
			return errors.New("invalid DNS ingress target")
		}
	}
	return nil
}

func (spec *CertificateSpec) normalize() error {
	if !validName(spec.DNSProviderRef.Name) || len(spec.DNSNames) == 0 || len(spec.DNSNames) > 32 {
		return errors.New("Certificate requires dnsProviderRef and 1..32 dnsNames")
	}
	slices.Sort(spec.DNSNames)
	for i, name := range spec.DNSNames {
		if !ValidCertificateDNSName(name) || (i > 0 && spec.DNSNames[i-1] == name) {
			return errors.New("Certificate dnsNames must be unique canonical names or explicit wildcards")
		}
	}
	return nil
}

func (set Set) validateDNS() error {
	providers, _, err := set.providerReferences()
	if err != nil {
		return err
	}
	dnsProviders := make(map[MetadataKey]DNSProviderSpec, len(set.DNSProviders))
	for _, item := range set.DNSProviders {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		if _, exists := dnsProviders[key]; exists || ManagementName(key.Name) {
			return invalidDeclaration(DNSProviderKind, item.Metadata, errors.New("duplicate or reserved DNSProvider identity"))
		}
		cf := item.Spec.Cloudflare
		if _, exists := providers[MetadataKey{key.Project, cf.TokenRef.Provider}]; !exists {
			return invalidDeclaration(DNSProviderKind, item.Metadata, errors.New("DNSProvider tokenRef must select a declared same-project SecretProvider"))
		}
		if set.IncusOps != nil && !slices.Contains(set.IncusOps.Spec.BrokerProviders, cf.TokenRef.Provider) {
			return invalidDeclaration(DNSProviderKind, item.Metadata, errors.New("DNSProvider tokenRef provider must be listed by the IncusOps"))
		}
		dnsProviders[key] = item.Spec
	}
	certs := make(map[MetadataKey]bool, len(set.Certificates))
	for _, cert := range set.Certificates {
		key := MetadataKey{cert.Metadata.Project, cert.Metadata.Name}
		if certs[key] || ManagementName(key.Name) {
			return invalidDeclaration(CertificateKind, cert.Metadata, errors.New("duplicate or reserved Certificate identity"))
		}
		provider, exists := dnsProviders[MetadataKey{key.Project, cert.Spec.DNSProviderRef.Name}]
		if !exists {
			return invalidDeclaration(CertificateKind, cert.Metadata, errors.New("Certificate dnsProviderRef must select a same-project DNSProvider"))
		}
		for _, dnsName := range cert.Spec.DNSNames {
			check := strings.TrimPrefix(dnsName, "*.")
			if !DNSNameWithin(check, provider.Cloudflare.Zone) ||
				!slices.ContainsFunc(provider.AllowedDomains, func(domain string) bool {
					return DNSNameWithin(check, domain)
				}) {
				return invalidDeclaration(CertificateKind, cert.Metadata, errors.New("Certificate dnsName is outside DNSProvider allowedDomains"))
			}
		}
		certs[key] = true
	}
	type recordName struct{ zone, host string }
	seen := make(map[recordName]map[string]bool)
	for _, item := range set.Instances {
		for _, request := range item.Spec.DNS {
			provider, exists := dnsProviders[MetadataKey{item.Metadata.Project, request.ProviderRef.Name}]
			if !exists || ManagementName(item.Metadata.Name) {
				return invalidDeclaration(InstanceKind, item.Metadata, errors.New("DNS publication requires a same-project DNSProvider and a workload instance"))
			}
			cf := provider.Cloudflare
			if cf.Target == "" || cf.Owner == "" {
				return invalidDeclaration(InstanceKind, item.Metadata, errors.New("DNSProvider referenced by Instance.spec.dns requires target and owner"))
			}
			if request.Hostname == cf.Target || !DNSNameWithin(request.Hostname, cf.Zone) ||
				!slices.ContainsFunc(provider.AllowedDomains, func(domain string) bool {
					return DNSNameWithin(request.Hostname, domain)
				}) {
				return invalidDeclaration(InstanceKind, item.Metadata, errors.New("DNS hostname is out of scope or points to itself"))
			}
			key := recordName{cf.ZoneID, request.Hostname}
			kind := dnsTargetType(cf.Target)
			if seen[key][kind] || seen[key]["CNAME"] || (kind == "CNAME" && len(seen[key]) > 0) {
				return errors.New("DNS hostname has duplicate or conflicting record types in its zone")
			}
			if seen[key] == nil {
				seen[key] = make(map[string]bool)
			}
			seen[key][kind] = true
		}
	}
	return nil
}

func dnsTargetType(target string) string {
	address, err := netip.ParseAddr(target)
	switch {
	case err != nil:
		return "CNAME"
	case address.Is4():
		return "A"
	default:
		return "AAAA"
	}
}

// DNSGrants compiles broker-owned token projections from a validated snapshot.
func (set Set) DNSGrants(project string) (map[string]policy.DNSGrant, error) {
	if len(set.DNSProviders) == 0 {
		return nil, nil
	}
	if err := set.validateDNS(); err != nil {
		return nil, err
	}
	providers, _, err := set.providerReferences()
	if err != nil {
		return nil, err
	}
	result := make(map[string]policy.DNSGrant, len(set.DNSProviders))
	for _, item := range set.DNSProviders {
		if item.Metadata.Project != project {
			return nil, errors.New("DNSProvider is outside the configured project")
		}
		cf := item.Spec.Cloudflare
		projection, err := compileDirectProjection(project, cf.TokenRef, "", providers)
		if err != nil {
			return nil, err
		}
		result[item.Metadata.Name] = policy.DNSGrant{ZoneID: cf.ZoneID, Token: projection}
	}
	return result, nil
}

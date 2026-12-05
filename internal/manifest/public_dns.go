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
	Target   string          `json:"target"`
	Owner    string          `json:"owner"`
	TokenRef SecretReference `json:"tokenRef"`
}

var cloudflareZoneID = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (spec DNSProviderSpec) normalize() error {
	cf := spec.Cloudflare
	if spec.Type != "cloudflare" || cf == nil || !cloudflareZoneID.MatchString(cf.ZoneID) ||
		!ValidDNSName(cf.Zone) || !validName(cf.Owner) || !cf.TokenRef.valid() {
		return errors.New("invalid Cloudflare DNS provider scope or token reference")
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
	if ip, err := netip.ParseAddr(cf.Target); err == nil {
		if ip.Zone() != "" || ip.Is4In6() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
			return errors.New("DNS target must be an unscoped public ingress IP or hostname")
		}
	} else if !ValidDNSName(cf.Target) {
		return errors.New("invalid DNS ingress target")
	}
	return nil
}

func (set Set) validateDNS() error {
	providers := make(map[MetadataKey]DNSProviderSpec, len(set.DNSProviders))
	for _, item := range set.DNSProviders {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		if _, exists := providers[key]; exists || ManagementName(key.Name) {
			return errors.New("duplicate or reserved DNSProvider identity")
		}
		cf := item.Spec.Cloudflare
		found := false
		for _, secret := range set.Secrets {
			if secret.Metadata.Project == key.Project && secret.Metadata.Name == cf.TokenRef.Name &&
				secret.Spec.Type == "DNSAuth" && secret.Spec.Keys[cf.TokenRef.Key] != (SecretOutput{}) &&
				set.IncusOps != nil {
				for _, alias := range set.IncusOps.Spec.BrokerProviders {
					found = found || alias == secret.Spec.Provider
				}
			}
		}
		if !found {
			return errors.New("DNSProvider token must select a same-project DNSAuth output from a broker provider")
		}
		providers[key] = item.Spec
	}
	type recordName struct{ zone, host string }
	seen := make(map[recordName]map[string]bool)
	for _, item := range set.Instances {
		for _, request := range item.Spec.DNS {
			provider, exists := providers[MetadataKey{item.Metadata.Project, request.ProviderRef.Name}]
			if !exists || ManagementName(item.Metadata.Name) {
				return errors.New("DNS publication requires a same-project DNSProvider and a workload instance")
			}
			cf := provider.Cloudflare
			if request.Hostname == cf.Target || !DNSNameWithin(request.Hostname, cf.Zone) ||
				!slices.ContainsFunc(provider.AllowedDomains, func(domain string) bool {
					return DNSNameWithin(request.Hostname, domain)
				}) {
				return errors.New("DNS hostname is out of scope or points to itself")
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
	providers, protected, err := set.providerReferences()
	if err != nil {
		return nil, err
	}
	secrets := make(map[MetadataKey]SecretSpec, len(set.Secrets))
	for _, secret := range set.Secrets {
		secrets[MetadataKey{secret.Metadata.Project, secret.Metadata.Name}] = secret.Spec
	}
	// The credential's source keys are reserved even when a workload creates
	// another Secret alias for the same provider output.
	dnsKeys := make(map[string]map[string]bool)
	result := make(map[string]policy.DNSGrant, len(set.DNSProviders))
	for _, item := range set.DNSProviders {
		if item.Metadata.Project != project {
			return nil, errors.New("DNSProvider is outside the configured project")
		}
		cf := item.Spec.Cloudflare
		secret := secrets[MetadataKey{project, cf.TokenRef.Name}]
		source := providers[MetadataKey{project, secret.Provider}]
		output := secret.Keys[cf.TokenRef.Key]
		projection := compileProjection(project, source, secret, output, providers, secrets)
		plan, err := projection.Plan()
		if err != nil {
			return nil, err
		}
		sourceID := projectionSourceIdentity(projection.Source)
		if dnsKeys[sourceID] == nil {
			dnsKeys[sourceID] = make(map[string]bool)
		}
		for _, key := range plan.Keys {
			if source.LocalFile != nil && (protected[providerKey{provider: MetadataKey{project, secret.Provider}}] ||
				protected[providerKey{MetadataKey{project, secret.Provider}, key}]) {
				return nil, errors.New("DNS credential cannot reuse protected management inputs")
			}
			dnsKeys[sourceID][key] = true
		}
		result[item.Metadata.Name] = policy.DNSGrant{ZoneID: cf.ZoneID, Token: projection}
	}
	for key, secret := range secrets {
		if secret.Type == "DNSAuth" {
			continue
		}
		provider := providers[MetadataKey{key.Project, secret.Provider}]
		for _, output := range secret.Keys {
			projection := compileProjection(key.Project, provider, secret, output, providers, secrets)
			reserved := dnsKeys[projectionSourceIdentity(projection.Source)]
			if len(reserved) == 0 {
				continue
			}
			plan, err := projection.Plan()
			if err != nil {
				return nil, err
			}
			for _, input := range plan.Keys {
				if reserved[input] {
					return nil, errors.New("DNS credentials cannot be exposed through another Secret type")
				}
			}
		}
	}
	return result, nil
}

func projectionSourceIdentity(source policy.ProviderSource) string {
	if source.Doppler != nil {
		return "doppler/" + source.Doppler.Project + "/" + source.Doppler.Config
	}
	if source.LocalFile != nil {
		return "file/" + source.LocalFile.Volume + "/" + source.LocalFile.Directory
	}
	return ""
}

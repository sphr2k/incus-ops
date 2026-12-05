package manifest

import "testing"

func TestDNSReferenceScope(t *testing.T) {
	meta := func(name string) Metadata { return Metadata{Name: name, Project: "apps"} }
	set := Set{
		IncusOps: &IncusOps{Metadata: meta("deployment"), Spec: IncusOpsSpec{BrokerProviders: []string{"doppler"}}},
		DNSProviders: []DNSProvider{{Metadata: meta("public"), Spec: DNSProviderSpec{
			Type: "cloudflare", AllowedDomains: []string{"apps.example.net"},
			Cloudflare: &CloudflareDNSSpec{ZoneID: "00000000000000000000000000000000", Zone: "example.net", Target: "ingress.example.net", TokenRef: SecretReference{Name: "cf-token", Key: "token"}},
		}}},
		Secrets: []Secret{{Metadata: meta("cf-token"), Spec: SecretSpec{
			Type: "DNSAuth", Provider: "doppler", Keys: map[string]SecretOutput{"token": {Key: "cf-token"}},
		}}},
		Instances: []Instance{{Metadata: meta("web"), Spec: InstanceSpec{
			DNS: []DNSPublication{
				{Hostname: "web.apps.example.net", ProviderRef: NamedReference{Name: "public"}},
				{Hostname: "apps.example.net", ProviderRef: NamedReference{Name: "public"}},
			},
		}}},
	}
	if err := set.validateDNS(); err != nil {
		t.Fatal(err)
	}
	set.Secrets[0].Spec.Type = "Workload"
	if err := set.validateDNS(); err == nil {
		t.Fatal("accepted a workload secret as a DNS credential")
	}
	set.Secrets[0].Spec.Type = "DNSAuth"
	request := &set.Instances[0].Spec.DNS[0]
	for _, hostname := range []string{"web.other.example", "web.notapps.example.net", "web.example.net"} {
		request.Hostname = hostname
		if err := set.validateDNS(); err == nil {
			t.Fatalf("accepted hostname outside the provider allowlist: %s", hostname)
		}
	}
	request.Hostname = "web.apps.example.net"
	request.ProviderRef.Name = "missing"
	if err := set.validateDNS(); err == nil {
		t.Fatal("accepted an unresolved provider")
	}
	request.ProviderRef.Name = "public"
	set.Instances[0].Metadata.Project = "elsewhere"
	if err := set.validateDNS(); err == nil {
		t.Fatal("accepted a provider reference across projects")
	}
	set.Instances[0].Metadata.Project = "apps"

	provider := set.DNSProviders[0]
	v4 := *provider.Spec.Cloudflare
	v4.Target = "203.0.113.8"
	set.DNSProviders[0].Spec.Cloudflare = &v4
	v6 := v4
	v6.Target = "2001:db8::8"
	provider.Metadata.Name, provider.Spec.Cloudflare = "second", &v6
	set.DNSProviders = append(set.DNSProviders, provider)
	set.Instances[0].Spec.DNS = append(set.Instances[0].Spec.DNS, DNSPublication{Hostname: request.Hostname, ProviderRef: NamedReference{Name: "second"}})
	if err := set.validateDNS(); err != nil {
		t.Fatalf("valid dual-stack claim: %v", err)
	}
	for _, target := range []string{"203.0.113.9", "other.example.org"} {
		v6.Target = target
		if err := set.validateDNS(); err == nil {
			t.Fatalf("accepted conflicting target %s", target)
		}
	}
}

func TestDNSProviderDomainAllowlist(t *testing.T) {
	provider := DNSProviderSpec{Type: "cloudflare", Cloudflare: &CloudflareDNSSpec{
		ZoneID: "00000000000000000000000000000000", Zone: "example.net", Target: "203.0.113.8",
		Owner: "test", TokenRef: SecretReference{Name: "dns", Key: "token"},
	}}
	for _, domains := range [][]string{nil, {"*.example.net"}, {"notexample.net"}, {"example.net", "example.net"}} {
		provider.AllowedDomains = domains
		if err := provider.normalize(); err == nil {
			t.Fatalf("accepted invalid allowlist %v", domains)
		}
	}
	provider.AllowedDomains = []string{"apps.example.net", "example.net"}
	if err := provider.normalize(); err != nil {
		t.Fatal(err)
	}
}

func TestDNSCredentialInstanceEnvironmentRequiresExplicitReference(t *testing.T) {
	secret := SecretSpec{
		Type: "DNSAuth", Provider: "doppler", Keys: map[string]SecretOutput{"token": {Key: "CF_TOKEN"}},
	}
	if err := secret.normalize(); err != nil {
		t.Fatal(err)
	}
	project := "apps"
	providers := map[MetadataKey]SecretProviderSpec{}
	instance := Instance{Metadata: Metadata{Name: "edge", Project: project}, Spec: InstanceSpec{
		Incus:     InstanceFields{Type: "container"},
		SecretEnv: map[string]SecretReference{"CLOUDFLARE_DNS_TOKEN": {Name: "dns", Key: "token"}},
	}}
	resolve := func() (SecretBindingSpec, error) {
		return resolveInstanceGrant(instance, nil, map[MetadataKey]SecretSpec{{project, "dns"}: secret}, providers, nil, nil)
	}
	if _, err := resolve(); err == nil {
		t.Fatal("gave a DNS credential to an instance without an explicit grant")
	}
	secret.InstanceRefs = []NamedReference{{Name: "edge"}}
	if grant, err := resolve(); err != nil || len(grant.Env) != 1 {
		t.Fatalf("explicit DNS credential grant: %+v, %v", grant.Env, err)
	}
	instance.Metadata.Name = "unrelated"
	if _, err := resolve(); err == nil {
		t.Fatal("gave a DNS credential to an unrelated instance")
	}
	instance.Metadata.Name = "edge"
	instance.Spec.SecretEnv = nil
	instance.Spec.Files = map[string]FileMount{"/run/incus-ops/secrets/token": {SecretRef: &SecretReference{Name: "dns", Key: "token"}}}
	if _, err := resolve(); err == nil {
		t.Fatal("exposed a DNS credential as a file")
	}
}

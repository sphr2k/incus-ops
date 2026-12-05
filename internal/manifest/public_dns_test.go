package manifest

import "testing"

func TestPublicDNSReferenceScope(t *testing.T) {
	meta := func(name string) Metadata { return Metadata{Name: name, Project: "apps"} }
	set := Set{
		IncusOps: &IncusOps{Metadata: meta("deployment"), Spec: IncusOpsSpec{BrokerProviders: []string{"doppler"}}},
		DNSProviders: []DNSProvider{{Metadata: meta("public"), Spec: DNSProviderSpec{
			Type:       "cloudflare",
			Cloudflare: &CloudflareDNSSpec{Zone: "example.net", Target: "ingress.example.net", TokenRef: SecretReference{Name: "cf-token", Key: "token"}},
		}}},
		Secrets: []Secret{{Metadata: meta("cf-token"), Spec: SecretSpec{
			Type: "DNSAuth", Provider: "doppler", Keys: map[string]SecretOutput{"token": {Key: "cf-token"}},
		}}},
		Instances: []Instance{{Metadata: meta("web"), Spec: InstanceSpec{
			PublicDNS: &PublicDNS{Hostname: "web.example.net", ProviderRef: "public"},
		}}},
	}
	if err := set.validatePublicDNS(); err != nil {
		t.Fatal(err)
	}
	set.Secrets[0].Spec.Type = "Workload"
	if err := set.validatePublicDNS(); err == nil {
		t.Fatal("accepted a workload secret as a DNS credential")
	}
	set.Secrets[0].Spec.Type = "DNSAuth"
	set.Instances[0].Spec.PublicDNS.Hostname = "web.other.example"
	if err := set.validatePublicDNS(); err == nil {
		t.Fatal("accepted a hostname outside the provider zone")
	}
}

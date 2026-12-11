package manifest

import (
	"testing"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// Admission and the material authority consult one protection model. It is
// keyed by what a source reads: an alias of the same Doppler config or the
// same directory is covered, a whole management credential volume is covered,
// and a declaration that is itself invalid protects everything.
func TestProtectedCredentialsFollowTheSourceNotTheAlias(t *testing.T) {
	local := func(name, volume, directory string) SecretProvider {
		return SecretProvider{Metadata: Metadata{Name: name, Project: "prod"},
			Spec: SecretProviderSpec{Type: "localFile", LocalFile: &LocalFileSpec{Volume: volume, Directory: directory}}}
	}
	doppler := func(name, config string) SecretProvider {
		return SecretProvider{Metadata: Metadata{Name: name, Project: "prod"}, Spec: SecretProviderSpec{Type: "doppler",
			Doppler: &DopplerSpec{Project: "lab", Config: config, TokenRef: &DirectSecretRef{Provider: "tokens", Key: config + "-token"}}}}
	}
	set := Set{
		IncusOps: &IncusOps{Metadata: Metadata{Name: "incus-ops", Project: "prod"}, Spec: IncusOpsSpec{
			BrokerProviders: []string{"primary", "alias", "other"},
			Credentials: &ManagementCredentials{
				IncusClientCertificate: DirectSecretRef{Provider: "management", Key: "client.crt"},
				IncusClientKey:         DirectSecretRef{Provider: "management", Key: "client.key"},
			},
		}},
		Providers: []SecretProvider{
			local("management", "ops-management", "private"), local("tokens", "ops-tokens", "tokens"),
			doppler("primary", "prd"), doppler("other", "dev"),
		},
		DNSProviders: []DNSProvider{{Metadata: Metadata{Name: "dns", Project: "prod"}, Spec: DNSProviderSpec{
			Cloudflare: &CloudflareDNSSpec{TokenRef: DirectSecretRef{Provider: "primary", Key: "CLOUDFLARE_TOKEN"}}}}},
	}
	// A second provider name for the same Doppler config shares its token.
	alias := doppler("alias", "prd")
	alias.Spec.Doppler.TokenRef.Key = "alias-token"
	set.Providers = append(set.Providers, alias)

	if _, _, err := set.providerReferences(); err != nil {
		t.Fatalf("fixture declaration is not admissible: %v", err)
	}
	protected := set.ProtectedCredentials()
	dopplerSource := func(config string) policy.ProviderSource {
		return policy.ProviderSource{Doppler: &policy.DopplerSource{Project: "lab", Config: config,
			Token: policy.LocalSource{Volume: "ops-tokens", Directory: "tokens"}, TokenKey: "irrelevant"}}
	}
	localSource := func(volume, directory string) policy.ProviderSource {
		return policy.ProviderSource{LocalFile: &policy.LocalSource{Volume: volume, Directory: directory}}
	}
	for _, test := range []struct {
		name   string
		source policy.ProviderSource
		key    string
		want   bool
	}{
		{"DNS token in its Doppler config, whichever alias reads it", dopplerSource("prd"), "CLOUDFLARE_TOKEN", true},
		{"another key of that config", dopplerSource("prd"), "APP_KEY", false},
		{"the same key name in another config", dopplerSource("dev"), "CLOUDFLARE_TOKEN", false},
		{"a provider token file", localSource("ops-tokens", "tokens"), "prd-token", true},
		{"the alias's token file", localSource("ops-tokens", "tokens"), "alias-token", true},
		{"an unclaimed file beside the tokens", localSource("ops-tokens", "tokens"), "app-public", false},
		{"a management credential", localSource("ops-management", "private"), "client.key", true},
		{"another file on the management volume", localSource("ops-management", "private"), "anything", true},
		{"another directory of the management volume", localSource("ops-management", "elsewhere"), "anything", true},
		{"an empty source", policy.ProviderSource{}, "client.key", false},
	} {
		if got := protected.Protects(test.source, test.key); got != test.want {
			t.Errorf("%s: protected = %t, want %t", test.name, got, test.want)
		}
	}

	// An inadmissible declaration cannot show anything to be unprotected.
	broken := set
	broken.Providers = append([]SecretProvider{local("management", "ops-management", "duplicate")}, set.Providers...)
	if _, _, err := broken.providerReferences(); err == nil {
		t.Fatal("fixture: duplicate provider identity was admitted")
	}
	if !broken.ProtectedCredentials().Protects(dopplerSource("prd"), "APP_KEY") {
		t.Error("an inadmissible declaration left a key unprotected")
	}
}

package manifest

import (
	"testing"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// Admission and the material authority consult one protection model. It is
// keyed by what a source reads: an alias of the same Doppler config is covered,
// every file of an ops- volume is covered, and a declaration that is itself
// invalid protects everything.
func TestProtectedCredentialsFollowTheSourceNotTheAlias(t *testing.T) {
	doppler := func(name, config string) SecretProvider {
		return SecretProvider{Metadata: Metadata{Name: name, Project: "prod"}, Spec: SecretProviderSpec{Type: "doppler",
			Doppler: &DopplerSpec{Project: "lab", Config: config}}}
	}
	set := Set{
		IncusOps: &IncusOps{Metadata: Metadata{Name: "incus-ops", Project: "prod"}, Spec: IncusOpsSpec{
			BrokerProviders: []string{"primary", "alias", "other"},
		}},
		Providers: []SecretProvider{doppler("primary", "prd"), doppler("other", "dev")},
		DNSProviders: []DNSProvider{{Metadata: Metadata{Name: "dns", Project: "prod"}, Spec: DNSProviderSpec{
			Cloudflare: &CloudflareDNSSpec{TokenRef: DirectSecretRef{Provider: "primary", Key: "CLOUDFLARE_TOKEN"}}}}},
	}
	// A second provider name for the same Doppler config reads the same config.
	set.Providers = append(set.Providers, doppler("alias", "prd"))

	if _, _, err := set.providerReferences(); err != nil {
		t.Fatalf("fixture declaration is not admissible: %v", err)
	}
	protected := set.ProtectedCredentials()
	dopplerSource := func(config string) policy.ProviderSource {
		return policy.ProviderSource{Doppler: &policy.DopplerSource{Project: "lab", Config: config, Provider: "primary"}}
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
		{"a management credential", localSource("ops-credentials", "incus-client.key"), "incus-client.key", true},
		{"a Doppler token file", localSource("ops-credentials", "providers"), "doppler", true},
		{"any file of an ops- volume, which belongs to incus-ops", localSource("ops-inputs", "public"), "app-public", true},
		{"a workload localFile key", localSource("app-secrets", "app"), "APP_KEY", false},
		{"an empty source", policy.ProviderSource{}, "client.key", false},
	} {
		if got := protected.Protects(test.source, test.key); got != test.want {
			t.Errorf("%s: protected = %t, want %t", test.name, got, test.want)
		}
	}

	// An inadmissible declaration cannot show anything to be unprotected.
	broken := set
	broken.Providers = append([]SecretProvider{doppler("primary", "dup")}, set.Providers...)
	if _, _, err := broken.providerReferences(); err == nil {
		t.Fatal("fixture: duplicate provider identity was admitted")
	}
	if !broken.ProtectedCredentials().Protects(dopplerSource("prd"), "APP_KEY") {
		t.Error("an inadmissible declaration left a key unprotected")
	}
}

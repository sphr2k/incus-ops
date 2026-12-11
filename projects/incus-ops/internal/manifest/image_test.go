package manifest

import (
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestRegistryAuthImageScope(t *testing.T) {
	const input = `apiVersion: incus-ops.io/v1alpha1
kind: ManagementConfiguration
metadata: {name: management}
spec:
  volumes: { ops-tokens: { directory: private } }
  incus:
    clientCertificate: { valueFrom: { volumeRef: { volume: ops-tokens, key: client.crt } } }
    clientKey: { valueFrom: { volumeRef: { volume: ops-tokens, key: client.key } } }
  providers:
    doppler: { token: { valueFrom: { volumeRef: { volume: ops-tokens, key: provider-token } } } }
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: doppler}
spec:
  type: doppler
  doppler: {project: sample, config: dry}
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: demo}
spec:
  incus: {type: container, architecture: x86_64}
  source:
    oci:
      registry: "https://REGISTRY.example:443"
      repository: example/app
      digest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
      pullAuth:
        username: {provider: doppler, key: REGISTRY_USERNAME}
        password: {provider: doppler, key: REGISTRY_PASSWORD}
`
	for _, tc := range []struct {
		name, from, to string
		rejected       bool
	}{
		{name: "canonical registry", from: "", to: ""},
		{name: "missing provider", from: "provider: doppler, key: REGISTRY_USERNAME", to: "provider: missing, key: REGISTRY_USERNAME", rejected: true},
		{name: "bootstrap token reuse", from: "provider: doppler, key: REGISTRY_PASSWORD", to: "provider: local, key: provider-token", rejected: true},
		{name: "unpinned", from: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", to: "latest", rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set, err := Decode("home", strings.NewReader(strings.Replace(input, tc.from, tc.to, 1)))
			if err == nil {
				var grants []policy.RegistryGrant
				grants, err = set.RegistryGrants()
				if err == nil && (len(grants) != 1 || grants[0].Target.Image != "demo" || grants[0].Target.Registry != "https://registry.example") {
					t.Fatalf("grant must be scoped to the instance and canonical registry: %+v", grants)
				}
			}
			if (err != nil) != tc.rejected {
				t.Fatalf("validation = %v, rejected = %t", err, tc.rejected)
			}
		})
	}
}

func TestWorkloadCannotAliasRegistryProviderKey(t *testing.T) {
	const input = `apiVersion: incus-ops.io/v1alpha1
kind: ManagementConfiguration
metadata: {name: management}
spec:
  volumes: { ops-tokens: { directory: private } }
  incus:
    clientCertificate: { valueFrom: { volumeRef: { volume: ops-tokens, key: client.crt } } }
    clientKey: { valueFrom: { volumeRef: { volume: ops-tokens, key: client.key } } }
  providers:
    doppler: { token: { valueFrom: { volumeRef: { volume: ops-tokens, key: provider-token } } } }
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: doppler}
spec:
  type: doppler
  doppler: {project: sample, config: dry}
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: puller}
spec:
  incus: {type: container, architecture: x86_64}
  source:
    oci:
      registry: "https://registry.example"
      repository: example/app
      digest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
      pullAuth:
        username: {provider: doppler, key: REGISTRY_USERNAME}
        password: {provider: doppler, key: REGISTRY_PASSWORD}
`
	for _, entry := range []struct {
		key    string
		denied bool
	}{{"PUBLIC_VALUE", false}, {"REGISTRY_PASSWORD", true}} {
		cfg := `apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: {name: app-cfg}
spec:
  env:
    VALUE: {valueFrom: {secretRef: {provider: doppler, key: "` + entry.key + `"}}}
`
		app := instanceFixture("", `configurationRefs: [{name: "app-cfg"}]`)
		if _, err := Decode("home", strings.NewReader(app), strings.NewReader(cfg), strings.NewReader(input)); (err != nil) != entry.denied {
			t.Fatalf("entry %q: validation = %v, denied = %t", entry.key, err, entry.denied)
		}
	}
}

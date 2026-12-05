package manifest

import (
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestRegistryAuthImageScope(t *testing.T) {
	const input = `apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: local}
spec:
  type: localFile
  localFile: {volume: ops-tokens, directory: private}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: doppler}
spec:
  type: doppler
  doppler: {project: sample, config: dry, tokenRef: {name: token, key: credential}}
---
apiVersion: incus-ops.io/v1alpha1
kind: Secret
metadata: {name: token}
spec: {provider: local, keys: {credential: provider-token}}
---
apiVersion: incus-ops.io/v1alpha1
kind: Secret
metadata: {name: pull}
spec:
  provider: doppler
  type: RegistryAuth
  scope: {registry: "https://registry.example", repositories: ["example/app"]}
  keys: {username: REGISTRY_USERNAME, password: REGISTRY_PASSWORD}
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
      pullSecretRef: {name: pull}
`
	for _, tc := range []struct {
		name, from, to string
		rejected       bool
	}{
		{name: "canonical registry", from: "", to: ""},
		{name: "wrong registry", from: "REGISTRY.example:443", to: "other.example", rejected: true},
		{name: "wrong port", from: "REGISTRY.example:443", to: "registry.example:444", rejected: true},
		{name: "wrong repository", from: "repository: example/app", to: "repository: example/app2", rejected: true},
		{name: "wrong secret", from: "pullSecretRef: {name: pull}", to: "pullSecretRef: {name: token}", rejected: true},
		{name: "different secret project", from: "metadata: {name: pull}", to: "metadata: {name: pull, project: other}", rejected: true},
		{name: "unpinned", from: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", to: "latest", rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set, err := Decode("home", strings.NewReader(strings.Replace(input, tc.from, tc.to, 1)))
			if err == nil {
				var grants []policy.RegistryGrant
				grants, err = set.RegistryGrants()
				if err == nil && (len(grants) != 1 || grants[0].Target.Image != "demo") {
					t.Fatalf("grant must be scoped to the instance: %+v", grants)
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
kind: SecretProvider
metadata: {name: local}
spec:
  type: localFile
  localFile: {volume: ops-tokens, directory: private}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: doppler}
spec:
  type: doppler
  doppler: {project: sample, config: dry, tokenRef: {name: token, key: credential}}
---
apiVersion: incus-ops.io/v1alpha1
kind: Secret
metadata: {name: token}
spec: {provider: local, keys: {credential: provider-token}}
---
apiVersion: incus-ops.io/v1alpha1
kind: Secret
metadata: {name: pull}
spec:
  provider: doppler
  type: RegistryAuth
  scope: {registry: "https://registry.example", repositories: ["example/app"]}
  keys: {username: REGISTRY_USERNAME, password: REGISTRY_PASSWORD}
---
apiVersion: incus-ops.io/v1alpha1
kind: Secret
metadata: {name: app-secrets}
spec:
  provider: doppler
  keys: {visible: PUBLIC_VALUE, hidden: REGISTRY_PASSWORD}
`
	for _, entry := range []struct {
		key    string
		denied bool
	}{{"visible", false}, {"hidden", true}} {
		app := instanceFixture("", `secretEnv: {VALUE: {name: "app-secrets", key: "`+entry.key+`"}}`)
		if _, err := Decode("home", strings.NewReader(app), strings.NewReader(input)); (err != nil) != entry.denied {
			t.Fatalf("entry %q: validation = %v, denied = %t", entry.key, err, entry.denied)
		}
	}
}

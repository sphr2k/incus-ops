package manifest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestConfigurationCanonicalGrammarAndLegacyRejection(t *testing.T) {
	// Legacy kinds and fields must be strictly rejected (clean break).
	for name, doc := range map[string]string{
		"legacy File": `
apiVersion: incus-ops.io/v1alpha1
kind: File
metadata: { name: app-config, project: prod }
spec: { content: "hello" }
`,
		"legacy Secret": `
apiVersion: incus-ops.io/v1alpha1
kind: Secret
metadata: { name: app-secret, project: prod }
spec: { provider: doppler, keys: { DB: DB } }
`,
		"legacy SecretBinding": `
apiVersion: incus-ops.io/v1alpha1
kind: SecretBinding
metadata: { name: app-binding, project: prod }
spec: { instanceRef: { kind: Instance, name: app }, provider: doppler, env: [{ name: DB, key: DB }] }
`,
		"legacy Instance.files": `
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: app, project: prod }
spec:
  powerState: Running
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  files: { /etc/app.conf: { fileRef: app } }
  incus: { type: container }
`,
		"legacy Instance.secretEnv": `
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: app, project: prod }
spec:
  powerState: Running
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  secretEnv: { DB: { name: app, key: DB } }
  incus: { type: container }
`,
		"legacy OCI pullSecretRef": `
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: app, project: prod }
spec:
  powerState: Running
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  source:
    oci:
      registry: https://ghcr.io
      repository: sphr2k/app
      digest: sha256:` + strings.Repeat("a", 64) + `
      pullSecretRef: { name: reg }
  incus: { type: container, architecture: x86_64 }
`,
		"env activation forbidden": `
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: app, project: prod }
spec:
  env:
    LOG_LEVEL: { value: info, activation: Live }
`,
		"tree child activation forbidden": `
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: app, project: prod }
spec:
  files:
    /etc/app:
      tree:
        a.yaml: { value: "x", activation: Live }
`,
	} {
		if _, err := Decode("prod", strings.NewReader(doc)); err == nil {
			t.Fatalf("%s was unexpectedly accepted", name)
		}
	}
}

func TestConfigurationCompileGitAssetsStructuredTreeAndMultiConsumer(t *testing.T) {
	manifestYAML := `
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: { name: bootstrap-tokens, project: prod }
spec:
  type: localFile
  localFile: { volume: ops-broker-tokens, directory: tokens }
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: { name: workload-secrets, project: prod }
spec:
  type: doppler
  maxAge: 24h
  refreshInterval: 5m
  doppler:
    project: homelab
    config: prod
    tokenRef: { provider: bootstrap-tokens, key: doppler.token }
---
apiVersion: incus-ops.io/v1alpha1
kind: DNSProvider
metadata: { name: cloudflare, project: prod }
spec:
  type: cloudflare
  allowedDomains: ["apps.example.test"]
  cloudflare:
    zoneID: ` + strings.Repeat("a", 32) + `
    zone: example.test
    tokenRef: { provider: workload-secrets, key: CF_TOKEN }
---
apiVersion: incus-ops.io/v1alpha1
kind: Certificate
metadata: { name: edge-wildcard, project: prod }
spec:
  dnsNames: ["*.apps.example.test"]
  dnsProviderRef: { name: cloudflare }
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: gateway-resources, project: prod }
spec:
  env:
    LOG_LEVEL: { value: info }
    SETTINGS: { valueFrom: { gitPath: assets/app/settings.json } }
    DB_PASSWORD: { valueFrom: { secretRef: { provider: workload-secrets, key: DB_PASSWORD } } }
  files:
    /etc/app/config.yaml:
      valueFrom: { gitPath: assets/app/config.yaml }
    /etc/envoy-gateway/resources:
      activation: Live
      tree:
        gateway.yaml:
          valueFrom: { gitPath: assets/gateway/gateway.yaml }
        routes:
          valueFrom: { gitPath: assets/gateway/routes }
        oidc-secret.yaml:
          yaml:
            apiVersion: v1
            kind: Secret
            metadata: { name: console-oidc, namespace: default }
            data:
              client-secret:
                valueFrom:
                  secretRef: { provider: workload-secrets, key: OIDC_JSON, pointer: /client/secret }
                  encoding: Base64
            escaped:
              literal:
                valueFrom: verbatim
        tls-secret.yaml:
          yaml:
            apiVersion: v1
            kind: Secret
            data:
              tls.crt:
                valueFrom:
                  certificateRef: { name: edge-wildcard, part: Chain }
                  encoding: Base64
              tls.key:
                valueFrom:
                  certificateRef: { name: edge-wildcard, part: PrivateKey }
                  encoding: Base64
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: gateway, project: prod }
spec:
  powerState: Running
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  configurationRefs: [{ name: gateway-resources }]
  incus:
    type: container
    source: { type: image, protocol: oci, server: https://ghcr.io, alias: envoy/gateway@sha256:` + strings.Repeat("b", 64) + ` }
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: gateway-b, project: prod }
spec:
  powerState: Running
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  configurationRefs: [{ name: gateway-resources }]
  incus:
    type: container
    source: { type: image, protocol: oci, server: https://ghcr.io, alias: envoy/gateway@sha256:` + strings.Repeat("b", 64) + ` }
`
	set, err := Decode("prod", strings.NewReader(manifestYAML))
	if err != nil {
		t.Fatalf("Decode failed: %v", err)
	}

	// Create local asset tree and load via LoadLocalAssets.
	repoDir := t.TempDir()
	writeAsset := func(rel, content string) {
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeAsset("assets/app/settings.json", `{"mode":"fast"}`)
	writeAsset("assets/app/config.yaml", "key: val\n")
	writeAsset("assets/gateway/gateway.yaml", "kind: Gateway\n")
	writeAsset("assets/gateway/routes/app.yaml", "kind: HTTPRoute\n")

	assets, err := LoadLocalAssets(repoDir, "", set.ReferencedGitPaths())
	if err != nil {
		t.Fatalf("LoadLocalAssets failed: %v", err)
	}
	if err := set.BindAssets("", assets); err != nil {
		t.Fatalf("BindAssets failed: %v", err)
	}

	// Round-trip through EncodeSnapshot / DecodeSnapshot to verify journal asset persistence.
	raw, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatalf("EncodeSnapshot failed: %v", err)
	}
	restored, err := DecodeSnapshot(raw)
	if err != nil {
		t.Fatalf("DecodeSnapshot failed: %v", err)
	}
	if len(restored.Assets) != len(set.Assets) {
		t.Fatalf("snapshot lost assets: got %d want %d", len(restored.Assets), len(set.Assets))
	}

	compiled, err := restored.CompileInstanceConfigurations()
	if err != nil {
		t.Fatalf("CompileInstanceConfigurations failed: %v", err)
	}
	if len(compiled) != 2 {
		t.Fatalf("expected 2 independent consumer compilations, got %d", len(compiled))
	}
	// The compiled result is byte-stable: compiling the unchanged set again,
	// also from the authored set before the snapshot round trip, yields the
	// same bytes. Activation and grants are derived from it.
	encode := func(compiled map[Identity]CompiledInstanceConfig) []byte {
		t.Helper()
		byName := make(map[string]CompiledInstanceConfig, len(compiled))
		for id, config := range compiled {
			byName[string(id.Kind)+"/"+id.Project+"/"+id.Name] = config
		}
		data, err := json.Marshal(byName)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	first := encode(compiled)
	for name, source := range map[string]Set{"restored": restored, "authored": set} {
		again, err := source.CompileInstanceConfigurations()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, encode(again)) {
			t.Fatalf("compiling the %s set changed the output", name)
		}
	}
	gw := compiled[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}]
	if gw.StaticEnv["LOG_LEVEL"] != "info" || gw.StaticEnv["SETTINGS"] != `{"mode":"fast"}` {
		t.Fatalf("unexpected static env: %+v", gw.StaticEnv)
	}
	if gw.Binding == nil || gw.Binding.RefreshInterval != 5*time.Minute {
		t.Fatalf("unexpected binding summary: %+v", gw.Binding)
	}
	if !slices.Equal(gw.Binding.LiveTreeRoots, []string{"/etc/envoy-gateway/resources"}) {
		t.Fatalf("Live roots of sensitive trees = %v", gw.Binding.LiveTreeRoots)
	}
	if gw.Binding.FileActivations["/etc/envoy-gateway/resources/oidc-secret.yaml"] != policy.ActivationLive {
		t.Fatalf("expected Live activation on sensitive tree file: %+v", gw.Binding.FileActivations)
	}
	if len(gw.SecretFiles) != 1 || gw.SecretFiles[0].StaticFiles["/etc/envoy-gateway/resources/routes/app.yaml"] != "kind: HTTPRoute\n" {
		t.Fatalf("expected non-secret gitPath directory siblings inside sensitive tree: %+v", gw.SecretFiles)
	}
}

func TestPurposeBoundKeysAreStrictlyProtectedFromWorkloads(t *testing.T) {
	base := `
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: { name: bootstrap-tokens, project: prod }
spec:
  type: localFile
  localFile: { volume: ops-broker-tokens, directory: tokens }
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: { name: workload-secrets, project: prod }
spec:
  type: doppler
  doppler:
    project: homelab
    config: prod
    tokenRef: { provider: bootstrap-tokens, key: doppler.token }
---
apiVersion: incus-ops.io/v1alpha1
kind: DNSProvider
metadata: { name: cloudflare, project: prod }
spec:
  type: cloudflare
  allowedDomains: ["apps.example.test"]
  cloudflare:
    zoneID: ` + strings.Repeat("a", 32) + `
    zone: example.test
    tokenRef: { provider: workload-secrets, key: CF_TOKEN }
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: app, project: prod }
spec:
  powerState: Running
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  configurationRefs: [{ name: leak }]
  source:
    oci:
      registry: https://ghcr.io
      repository: sphr2k/app
      digest: sha256:` + strings.Repeat("c", 64) + `
      pullAuth:
        username: { provider: workload-secrets, key: REG_USER }
        password: { provider: workload-secrets, key: REG_PASS }
  incus: { type: container, architecture: x86_64 }
`
	for name, leakCfg := range map[string]string{
		"DNS token": `
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: leak, project: prod }
spec:
  env: { LEAK: { valueFrom: { secretRef: { provider: workload-secrets, key: CF_TOKEN } } } }
`,
		"Registry password": `
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: leak, project: prod }
spec:
  env: { LEAK: { valueFrom: { secretRef: { provider: workload-secrets, key: REG_PASS } } } }
`,
		"Doppler bootstrap token": `
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: leak, project: prod }
spec:
  env: { LEAK: { valueFrom: { secretRef: { provider: bootstrap-tokens, key: doppler.token } } } }
`,
	} {
		if _, err := Decode("prod", strings.NewReader(base+leakCfg)); err == nil {
			t.Fatalf("workload was allowed to select protected %s", name)
		}
	}
}

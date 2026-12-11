package manifest

import (
	"strings"
	"testing"
)

func TestDNSProviderDirectTokenAndACMEOnlyOptionalTarget(t *testing.T) {
	// ACME-only DNSProvider may omit target and owner when only referenced by Certificate.
	acmeOnly := `
apiVersion: incus-ops.io/v1alpha1
kind: ManagementConfiguration
metadata: { name: management, project: prod }
spec:
  volumes: { ops-tokens: { directory: tokens } }
  incus:
    clientCertificate: { valueFrom: { volumeRef: { volume: ops-tokens, key: client.crt } } }
    clientKey: { valueFrom: { volumeRef: { volume: ops-tokens, key: client.key } } }
  providers:
    dns-secrets: { token: { valueFrom: { volumeRef: { volume: ops-tokens, key: doppler.token } } } }
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: { name: dns-secrets, project: prod }
spec:
  type: doppler
  doppler:
    project: homelab
    config: prod
---
apiVersion: incus-ops.io/v1alpha1
kind: DNSProvider
metadata: { name: cf, project: prod }
spec:
  type: cloudflare
  allowedDomains: ["apps.example.test"]
  cloudflare:
    zoneID: ` + strings.Repeat("a", 32) + `
    zone: example.test
    tokenRef: { provider: dns-secrets, key: CF_TOKEN }
---
apiVersion: incus-ops.io/v1alpha1
kind: Certificate
metadata: { name: edge, project: prod }
spec:
  dnsNames: ["*.apps.example.test"]
  dnsProviderRef: { name: cf }
`
	set, err := Decode("prod", strings.NewReader(acmeOnly))
	if err != nil {
		t.Fatalf("ACME-only DNSProvider should be valid without target/owner: %v", err)
	}
	grants, err := set.DNSGrants("prod")
	if err != nil || len(grants) != 1 || grants["cf"].Token.Key != "CF_TOKEN" {
		t.Fatalf("unexpected DNSGrants: %+v, err=%v", grants, err)
	}

	// Instance.spec.dns referencing a DNSProvider without target/owner must fail.
	withInstanceDNS := acmeOnly + `
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: web, project: prod }
spec:
  powerState: Running
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  dns: [{ hostname: app.apps.example.test, providerRef: { name: cf } }]
  incus: { type: container }
`
	if _, err := Decode("prod", strings.NewReader(withInstanceDNS)); err == nil {
		t.Fatal("Instance.spec.dns accepted a DNSProvider missing target and owner")
	}

	// Adding target and owner makes Instance.spec.dns valid.
	withTarget := strings.Replace(withInstanceDNS,
		"zone: example.test",
		"zone: example.test\n    target: 203.0.113.10\n    owner: ops-prod",
		1,
	)
	if _, err := Decode("prod", strings.NewReader(withTarget)); err != nil {
		t.Fatalf("Instance.spec.dns with target/owner failed: %v", err)
	}
}

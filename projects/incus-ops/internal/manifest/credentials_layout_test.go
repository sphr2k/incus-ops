package manifest

import (
	"fmt"
	"strings"
	"testing"
)

// managementDocument declares the two management roles, the IncusOps that
// selects them and the given providers. Management credentials are bootstrap
// input (ADR-044) and are never declared in a manifest.
func managementDocument(providers string) string {
	role := func(name, mode string) string {
		return fmt.Sprintf(`---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata:
  name: %s
  project: test
spec:
  source:
    oci:
      registry: https://ghcr.io
      repository: example/release
      digest: sha256:%s
  networkRef: {kind: Network, name: bridge}
  storagePool: local
  powerState: Running
  incus:
    type: container
    architecture: x86_64
    config:
      oci.entrypoint: /ko-app/incus-ops %s run
`, name, strings.Repeat("c", 64), mode)
	}
	return providers + `---
apiVersion: incus-ops.io/v1alpha1
kind: IncusOps
metadata:
  name: incus-ops
  project: test
spec:
  reconcilerRef: {name: controller}
  brokerRef: {name: secrets}
  brokerProviders: [doppler]
` + role("controller", "reconcile") + role("secrets", "broker")
}

const fixedDoppler = `---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata:
  name: doppler
  project: test
spec:
  type: doppler
  doppler:
    project: monitoring
    config: example
`

const opsLocalFile = `---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata:
  name: local-files
  project: test
spec:
  type: localFile
  localFile:
    volume: ops-inputs
    directory: management
`

func decodeDocument(t *testing.T, doc string) (Set, error) {
	t.Helper()
	return Decode("test", strings.NewReader(doc))
}

// A revision without the removed declarations decodes, yields the management
// identity and plans the bootstrap; the Doppler token comes from the layout.
func TestFixedLayoutRevisionDecodes(t *testing.T) {
	set, err := decodeDocument(t, managementDocument(fixedDoppler))
	if err != nil {
		t.Fatalf("the fixed-layout revision was rejected: %v", err)
	}
	sources := set.DopplerSources()
	if len(sources) != 1 || sources[0].Provider != "doppler" || sources[0].Project != "monitoring" {
		t.Fatalf("Doppler sources = %+v", sources)
	}
	if _, err := set.ManagementIdentity(); err != nil {
		t.Fatalf("management identity: %v", err)
	}
	if _, err := set.PlanBootstrap(); err != nil {
		t.Fatalf("bootstrap plan: %v", err)
	}
}

// ADR-044 removed the legacy declarations without a migration. Each form is
// refused with an error that names the decision.
func TestLegacyDeclarationsAreRejected(t *testing.T) {
	legacyCredentials := strings.Replace(managementDocument(fixedDoppler),
		"  brokerProviders: [doppler]\n",
		"  brokerProviders: [doppler]\n  credentials:\n    incusClientCertificate: {provider: local-files, key: client.crt}\n    incusClientKey: {provider: local-files, key: client.key}\n", 1)
	legacyCredentials = legacyCredentials + "\n" + opsLocalFile
	legacyToken := strings.Replace(managementDocument(fixedDoppler),
		"    config: example\n", "    config: example\n    tokenRef: {provider: local-files, key: doppler-token}\n", 1)
	legacyToken = legacyToken + "\n" + opsLocalFile
	for name, doc := range map[string]string{"credentials": legacyCredentials, "tokenRef": legacyToken} {
		if _, err := decodeDocument(t, doc); err == nil || !strings.Contains(err.Error(), "ADR-044") {
			t.Fatalf("legacy %s: error = %v, want a refusal naming ADR-044", name, err)
		}
	}
}

// An ops- volume belongs to incus-ops: no localFile provider may name one,
// while a workload localFile provider on another volume is admitted.
func TestOpsVolumesAreReserved(t *testing.T) {
	if _, err := decodeDocument(t, managementDocument(opsLocalFile+fixedDoppler)); err == nil {
		t.Fatal("a localFile provider on an ops- volume was admitted")
	}
	workload := `---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata:
  name: app-files
  project: test
spec:
  type: localFile
  localFile:
    volume: app-secrets
    directory: app
`
	if _, err := decodeDocument(t, managementDocument(workload+fixedDoppler)); err != nil {
		t.Fatalf("a workload localFile provider was rejected: %v", err)
	}
}

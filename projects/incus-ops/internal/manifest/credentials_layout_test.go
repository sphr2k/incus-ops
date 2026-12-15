package manifest

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// managementDocument declares the two management roles and the IncusOps that
// selects them. The credentials and the Doppler token are optional (ADR-044):
// legacy is the form that the preparation release still accepts.
func managementDocument(providers, credentials string) string {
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
  brokerProviders: [doppler]` + credentials + "\n" +
		role("controller", "reconcile") + role("secrets", "broker")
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

const legacyProviders = `---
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
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata:
  name: broker-tokens
  project: test
spec:
  type: localFile
  localFile:
    volume: ops-broker-inputs
    directory: secrets
---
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
    tokenRef: {provider: broker-tokens, key: doppler-token}
`

const legacyCredentials = `
  credentials:
    incusClientCertificate: {provider: local-files, key: client.crt}
    incusClientKey: {provider: local-files, key: client.key}`

func decodeDocument(t *testing.T, doc string) (Set, error) {
	t.Helper()
	return Decode("test", strings.NewReader(doc))
}

// A revision without the legacy fields decodes, validates and yields the
// management identity, and the Doppler token comes from the fixed layout.
func TestFixedLayoutRevisionDecodesWithoutLegacyFields(t *testing.T) {
	set, err := decodeDocument(t, managementDocument(fixedDoppler, ""))
	if err != nil {
		t.Fatalf("a revision without the legacy fields was rejected: %v", err)
	}
	if set.IncusOps.Spec.Credentials != nil {
		t.Fatal("the credentials declaration appeared from nothing")
	}
	sources := set.DopplerSources()
	if len(sources) != 1 || sources[0].Provider != "doppler" || sources[0].Project != "monitoring" {
		t.Fatalf("Doppler sources = %+v", sources)
	}
	if volumes := set.ProviderCredentialVolumes(); len(volumes) != 0 {
		t.Fatalf("a fixed-layout revision names volumes: %v", volumes)
	}
	if _, err := set.ManagementIdentity(); err != nil {
		t.Fatalf("management identity: %v", err)
	}
	// Authenticated Git has no legacy reference to check.
	if _, err := set.PlanBootstrap(true); err != nil {
		t.Fatalf("bootstrap plan: %v", err)
	}
}

// The legacy form still decodes during the preparation release, and its
// Doppler provider reads the same fixed token file.
func TestLegacyRevisionStillDecodes(t *testing.T) {
	set, err := decodeDocument(t, managementDocument(legacyProviders, legacyCredentials))
	if err != nil {
		t.Fatalf("the legacy form was rejected: %v", err)
	}
	if set.IncusOps.Spec.Credentials == nil || set.IncusOps.Spec.Credentials.IncusClientKey.Key != "client.key" {
		t.Fatal("the legacy declaration was lost")
	}
	// The Incus credentials and the Doppler token live on two legacy volumes.
	if got := set.LegacyCredentialVolumes(); !slices.Equal(got, []string{"ops-broker-inputs", "ops-inputs"}) {
		t.Fatalf("legacy volumes = %v", got)
	}
	sources := set.DopplerSources()
	if len(sources) != 1 || sources[0].Provider != "doppler" {
		t.Fatalf("Doppler sources = %+v", sources)
	}
}

// An ops- volume belongs to incus-ops. Only a legacy management credential may
// name one, and no other provider may.
func TestOpsVolumesAreReserved(t *testing.T) {
	unreferenced := `---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata:
  name: stray
  project: test
spec:
  type: localFile
  localFile:
    volume: ops-stray
    directory: private
`
	if _, err := decodeDocument(t, managementDocument(legacyProviders+unreferenced, legacyCredentials)); err == nil {
		t.Fatal("an ops- localFile provider that no legacy field references was admitted")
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
    volume: ops-inputs
    directory: app
`
	if _, err := decodeDocument(t, managementDocument(legacyProviders+workload, legacyCredentials)); err == nil {
		t.Fatal("a second provider on the management volume was admitted")
	}
}

// A token reference that names a volume of incus-ops is only admitted as the
// legacy migration source; the provider and its volume stay protected.
func TestLegacyManagementVolumeIsProtected(t *testing.T) {
	set, err := decodeDocument(t, managementDocument(legacyProviders, legacyCredentials))
	if err != nil {
		t.Fatal(err)
	}
	protected := set.ProtectedCredentials()
	if protected.everything {
		t.Fatal("a valid legacy declaration protects everything")
	}
	source := set.Providers[0].Spec.LocalFile
	if source == nil || source.Volume != "ops-inputs" {
		t.Fatalf("fixture provider = %+v", set.Providers[0].Spec)
	}
}

package manifest

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const managementFixture = "../management/testdata/cross-release/doppler-network"

// legacyManagementCredentials is the deprecated credential form of the
// fixture; managementConfiguration declares the same files (ADR-040).
const legacyManagementCredentials = `  credentials:
    incusClientCertificate:
      provider: "reconcile-files"
      key: "incus-client.crt"
    incusClientKey:
      provider: "reconcile-files"
      key: "incus-client.key"
    gitToken:
      provider: "reconcile-files"
      key: "git-token"
`

const managementConfiguration = `apiVersion: incus-ops.io/v1alpha1
kind: ManagementConfiguration
metadata:
  name: incus-ops
spec:
  volumes:
    ops-reconcile-keys: {directory: private, uid: 65532, gid: 65532}
    ops-broker-keys: {directory: private, uid: 65532, gid: 65532}
  incus:
    clientCertificate: {valueFrom: {volumeRef: {volume: ops-reconcile-keys, key: incus-client.crt}}}
    clientKey: {valueFrom: {volumeRef: {volume: ops-reconcile-keys, key: incus-client.key}}}
  git:
    token: {valueFrom: {volumeRef: {volume: ops-reconcile-keys, key: git-token}}}
  providers:
    doppler:
      token: {valueFrom: {volumeRef: {volume: ops-broker-keys, key: doppler-token}}}
`

const managedDoppler = `apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata:
  name: doppler
spec:
  type: doppler
  doppler:
    project: monitoring
    config: example
`

// fixtureDocuments returns the fixture with its management and provider files
// replaced by the given documents.
func fixtureDocuments(t *testing.T, replace func(name, content string) string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(managementFixture, "*.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("fixture: %v", err)
	}
	var documents []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if content := replace(filepath.Base(path), string(data)); content != "" {
			documents = append(documents, content)
		}
	}
	return documents
}

func decodeDocuments(t *testing.T, documents []string) (Set, error) {
	t.Helper()
	var joined strings.Builder
	for _, document := range documents {
		joined.WriteString("---\n" + document + "\n")
	}
	return Decode("monitoring", strings.NewReader(joined.String()))
}

func legacyManagementSet(t *testing.T) Set {
	t.Helper()
	documents := fixtureDocuments(t, func(_, content string) string { return content })
	if _, err := decodeDocuments(t, documents); err == nil {
		t.Fatal("Git admission accepted the removed credential form")
	}
	var joined strings.Builder
	for _, document := range documents {
		joined.WriteString("---\n" + document + "\n")
	}
	set, err := DecodeRemovedCredentialForm("monitoring", strings.NewReader(joined.String()))
	if err != nil {
		t.Fatalf("legacy fixture: %v", err)
	}
	return set
}

// managedDocuments migrates the fixture to a ManagementConfiguration; extra
// documents are appended and edit may change the migrated documents.
func managedDocuments(t *testing.T, edit func(string) string, extra ...string) []string {
	t.Helper()
	documents := fixtureDocuments(t, func(name, content string) string {
		switch name {
		case "management.yaml":
			if !strings.Contains(content, legacyManagementCredentials) {
				t.Fatal("fixture credentials changed")
			}
			return strings.Replace(content, legacyManagementCredentials, "", 1)
		case "providers.yaml":
			return managedDoppler
		}
		return content
	})
	documents = append(documents, managementConfiguration)
	for i := range documents {
		if edit != nil {
			documents[i] = edit(documents[i])
		}
	}
	return append(documents, extra...)
}

func managedSet(t *testing.T) Set {
	t.Helper()
	set, err := decodeDocuments(t, managedDocuments(t, nil))
	if err != nil {
		t.Fatalf("migrated fixture: %v", err)
	}
	return set
}

// A ManagementConfiguration that names the same volumes and keys compiles to
// the files of the deprecated form, so the role layout of a migrated
// deployment does not change.
func TestManagementConfigurationCompilesLikeTheDeprecatedForm(t *testing.T) {
	legacy, managed := legacyManagementSet(t), managedSet(t)
	want, err := legacy.ManagementCredentialFiles()
	if err != nil {
		t.Fatal(err)
	}
	got, err := managed.ManagementCredentialFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Volumes) != 2 || len(want.Volumes) != 0 {
		t.Fatalf("management volumes: got %+v, deprecated %+v", got.Volumes, want.Volumes)
	}
	got.Volumes = nil
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("compiled management files differ:\n got %+v\nwant %+v", got, want)
	}
	if !reflect.DeepEqual(managed.DopplerSources(), legacy.DopplerSources()) {
		t.Fatalf("Doppler sources differ: %+v, %+v", managed.DopplerSources(), legacy.DopplerSources())
	}
	if !reflect.DeepEqual(managed.ProviderCredentialVolumes(), []string{"ops-broker-keys"}) ||
		!reflect.DeepEqual(legacy.ProviderCredentialVolumes(), []string{"ops-broker-keys"}) {
		t.Fatalf("provider credential volumes: %v, %v", managed.ProviderCredentialVolumes(), legacy.ProviderCredentialVolumes())
	}
}

func TestManagementConfigurationRejectsUnsafeDeclarations(t *testing.T) {
	replace := func(old, new string) func(string) string {
		return func(document string) string { return strings.Replace(document, old, new, 1) }
	}
	localOnManagementVolume := `apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata:
  name: app-files
spec:
  type: localFile
  localFile: {volume: ops-reconcile-keys, directory: app}
`
	workloadReference := `apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata:
  name: reader
spec:
  source:
    oci:
      registry: "https://ghcr.io"
      repository: "example/reader"
      digest: "sha256:3333333333333333333333333333333333333333333333333333333333333333"
  storagePool: "metrics"
  powerState: "Running"
  configurationRefs:
    - name: incus-ops
  incus:
    architecture: "x86_64"
    type: "container"
`
	for _, test := range []struct {
		name  string
		edit  func(string) string
		extra []string
	}{
		{"a literal value", replace("clientKey: {valueFrom: {volumeRef: {volume: ops-reconcile-keys, key: incus-client.key}}}",
			`clientKey: {value: "inline"}`), nil},
		{"a provider source", replace("token: {valueFrom: {volumeRef: {volume: ops-reconcile-keys, key: git-token}}}",
			"token: {valueFrom: {secretRef: {provider: doppler, key: GIT_TOKEN}}}"), nil},
		{"an undeclared volume", replace("volume: ops-reconcile-keys, key: git-token", "volume: ops-other, key: git-token"), nil},
		{"two slots on one file", replace("key: git-token", "key: incus-client.key"), nil},
		{"an unused volume", replace("    ops-broker-keys: {directory: private, uid: 65532, gid: 65532}\n",
			"    ops-broker-keys: {directory: private, uid: 65532, gid: 65532}\n    ops-spare: {directory: private}\n"), nil},
		{"a non-management volume name", replace("ops-broker-keys", "broker-keys"), nil},
		{"a metrics socket volume", replace("ops-broker-keys", IncusMetricsVolumePrefix+"aa"), nil},
		{"a Doppler provider without a token slot", replace("  providers:\n    doppler:\n", "  providers:\n    other:\n"), nil},
		{"the deprecated credentials as well", replace("  brokerProviders:\n", legacyManagementCredentials+"  brokerProviders:\n"), nil},
		{"a Doppler tokenRef as well", replace("    config: example\n", "    config: example\n    tokenRef: {provider: broker-files, key: doppler-token}\n"),
			[]string{"apiVersion: incus-ops.io/v1alpha1\nkind: SecretProvider\nmetadata:\n  name: broker-files\nspec:\n  type: localFile\n  localFile: {volume: ops-other-keys, directory: private}\n"}},
		{"a workload localFile provider on a management volume", nil, []string{localOnManagementVolume}},
		{"a second ManagementConfiguration", nil, []string{strings.Replace(managementConfiguration, "name: incus-ops", "name: second", 1)}},
		{"a workload reference", nil, []string{workloadReference}},
		{"another project", replace("kind: ManagementConfiguration\nmetadata:\n", "kind: ManagementConfiguration\nmetadata:\n  project: other\n"), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := decodeDocuments(t, managedDocuments(t, test.edit, test.extra...))
			t.Log(err)
			if err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// Every volume of a ManagementConfiguration is protected as a whole: no
// directory or key on it is available to a workload or another provider.
func TestManagementConfigurationVolumesAreProtected(t *testing.T) {
	protected := managedSet(t).ProtectedCredentials()
	for _, test := range []struct {
		volume, directory, key string
		want                   bool
	}{
		{"ops-reconcile-keys", "private", "incus-client.key", true},
		{"ops-reconcile-keys", "elsewhere", "anything", true},
		{"ops-broker-keys", "private", "doppler-token", true},
		{"ops-app-files", "private", "anything", false},
	} {
		source := policy.ProviderSource{LocalFile: &policy.LocalSource{Volume: test.volume, Directory: test.directory}}
		if got := protected.Protects(source, test.key); got != test.want {
			t.Errorf("%s/%s/%s: protected %v, want %v", test.volume, test.directory, test.key, got, test.want)
		}
	}
}

// The identity binds the authored ManagementConfiguration, and a snapshot
// reproduces it. The deprecated form keeps the identity of earlier releases.
func TestManagementConfigurationBindsTheIdentity(t *testing.T) {
	legacy, managed := legacyManagementSet(t), managedSet(t)
	legacyID, err := legacy.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	managedID, err := managed.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if managedID == legacyID {
		t.Fatal("migrating the authored input kept the identity")
	}
	moved, err := decodeDocuments(t, managedDocuments(t, func(document string) string {
		return strings.Replace(document, "key: git-token", "key: git-token-2", 1)
	}))
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := moved.ManagementIdentity(); id == managedID {
		t.Fatal("a changed management slot kept the identity")
	}
	for scheme, set := range map[string]Set{"legacy": legacy, "managed": managed} {
		snapshot, err := EncodeSnapshot(set)
		if err != nil {
			t.Fatalf("%s: %v", scheme, err)
		}
		decoded, err := DecodeSnapshot(snapshot)
		if err != nil {
			t.Fatalf("%s: %v", scheme, err)
		}
		want, _ := set.ManagementIdentity()
		previous, _ := set.ManagementIdentityOf(PreviousManagementIdentityScheme)
		if got, _ := decoded.ManagementIdentity(); got != want {
			t.Fatalf("%s: snapshot identity %s, want %s", scheme, got, want)
		}
		if got, _ := decoded.ManagementIdentityOf(PreviousManagementIdentityScheme); got != previous {
			t.Fatalf("%s: snapshot scheme-1 identity differs", scheme)
		}
		if (decoded.ManagementConfiguration != nil) != (scheme == "managed") {
			t.Fatalf("%s: snapshot lost or invented the ManagementConfiguration", scheme)
		}
	}
}

// Migrating to a ManagementConfiguration on the same files is a supported
// management transition; one that moves a provider token is not.
func TestManagementConfigurationMigrationIsATransition(t *testing.T) {
	legacy, managed := legacyManagementSet(t), managedSet(t)
	transition, err := managed.ManagementTransition(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if !transition.CredentialsMigrated || transition.ImageChanged {
		t.Fatalf("unexpected transition %+v", transition)
	}
	back, err := legacy.ManagementTransition(managed)
	if err != nil || !back.CredentialsMigrated {
		t.Fatalf("migrating back: %+v, %v", back, err)
	}
	moved, err := decodeDocuments(t, managedDocuments(t, func(document string) string {
		return strings.Replace(document, "key: doppler-token", "key: doppler-token-2", 1)
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := moved.ManagementTransition(legacy); err == nil {
		t.Fatal("a moved provider token was a transition")
	}
}

// Git revisions cannot use the credential form ADR-040 removed, while a
// journal snapshot that a previous release wrote with it still decodes.
func TestGitRejectsTheRemovedCredentialForm(t *testing.T) {
	legacy := legacyManagementSet(t)
	for name, edit := range map[string]func(string, string) string{
		"IncusOps.spec.credentials": func(file, content string) string { return content },
		"Doppler tokenRef only": func(file, content string) string {
			switch file {
			case "management.yaml":
				return strings.Replace(content, legacyManagementCredentials, "", 1)
			case "providers.yaml":
				return content + "\n---\n" + managementConfiguration
			}
			return content
		},
		"no ManagementConfiguration": func(file, content string) string {
			switch file {
			case "management.yaml":
				return strings.Replace(content, legacyManagementCredentials, "", 1)
			case "providers.yaml":
				return managedDoppler
			}
			return content
		},
	} {
		_, err := decodeDocuments(t, fixtureDocuments(t, edit))
		if err == nil || !strings.Contains(err.Error(), "ADR-040") {
			t.Errorf("%s: Git admission returned %v", name, err)
		}
	}
	snapshot, err := EncodeSnapshot(legacy)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DecodeSnapshot(snapshot)
	if err != nil {
		t.Fatalf("a journal snapshot in the removed form no longer decodes: %v", err)
	}
	if _, err := restored.ManagementCredentialFiles(); err != nil {
		t.Fatalf("the removed form no longer compiles: %v", err)
	}
}

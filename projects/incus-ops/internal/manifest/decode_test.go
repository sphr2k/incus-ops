package manifest

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func instanceFixture(incusFields, specFields string) string {
	return `---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "Instance",
  metadata: {name: "demo"},
  spec: {
    incus: {
      type: "container",
      ` + incusFields + `
    },
    ` + specFields + `
  },
}
`
}

func TestDocumentedExamples(t *testing.T) {
	doc, err := os.ReadFile("../../../../docs/architecture/MANIFESTS.md")
	if err != nil {
		t.Fatal(err)
	}
	_, resources, found := strings.Cut(string(doc), "## 3. Instance API")
	if !found {
		t.Fatal("documented resource examples not found")
	}
	blocks := regexp.MustCompile("(?s)```yaml\n(.*?)```").FindAllStringSubmatch(resources, -1)
	var examples []io.Reader
	for _, block := range blocks {
		examples = append(examples, strings.NewReader(block[1]))
	}
	set, err := Decode("", examples...)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Instances) != 2 || len(set.StorageVolumes) != 1 || len(set.Configurations) != 1 {
		t.Fatal("expected runnable documented container, VM and custom volume")
	}
	container := set.Instances[0]
	payload, ok := container.Spec.Incus.CreatePayload(container.Metadata.Name)
	if !ok || payload.Source.Protocol != "oci" || payload.Start || payload.Restore != "" ||
		payload.Name != "demo" || payload.Config["limits.cpu"] != "1" ||
		payload.Devices["data"]["source"] != "demo-data" || !reflect.DeepEqual(payload.Profiles, []string{"default"}) {
		t.Fatalf("unexpected Incus payload: %+v", payload)
	}
	payload.Config["limits.cpu"] = "2"
	payload.Devices["data"]["source"] = "another-volume"
	if (*container.Spec.Incus.Config)["limits.cpu"] != "1" || (*container.Spec.Incus.Devices)["data"]["source"] != "demo-data" {
		t.Fatal("create mapping mutated manifest fields")
	}
	if _, ok := set.Instances[1].Spec.Incus.CreatePayload("homeassistant"); ok {
		t.Fatal("adoption-only manifest mapped to a create")
	}
	volume := set.StorageVolumes[0]
	post := volume.Spec.Incus.CreatePayload(volume.Metadata.Name)
	if post.Type != "custom" || post.ContentType != "filesystem" || post.Config["size"] != "10GiB" || post.Restore != "" {
		t.Fatalf("unexpected native volume object: %+v", post)
	}

	draft := regexp.MustCompile("(?s)```kyaml\n(.*?)```").FindStringSubmatch(resources)
	if draft == nil {
		t.Fatal("draft VM bootstrap example not found")
	}
	var node yaml.Node
	if err := yaml.NewDecoder(strings.NewReader(draft[1])).Decode(&node); err != nil {
		t.Fatal("invalid draft VM bootstrap syntax")
	}
	if err := validateNode(node.Content[0], 0, true); err != nil {
		t.Fatal(err)
	}
}

func TestRoundTripAndPresence(t *testing.T) {
	for _, fields := range []string{"", `profiles: [], config: {}, description: "", devices: {"no": {type: "disk", pool: "local", source: "external", path: "/data"}}`} {
		set, err := Decode("demo-project", strings.NewReader(instanceFixture(fields, "")))
		if err != nil {
			t.Fatal(err)
		}
		instance := set.Instances[0]
		wantPresence := fields != ""
		if (instance.Spec.Incus.Profiles != nil) != wantPresence ||
			(instance.Spec.Incus.Config != nil) != wantPresence ||
			(instance.Spec.Incus.Description != nil) != wantPresence {
			t.Fatalf("lost field presence: %+v", instance.Spec.Incus)
		}
		if instance.Spec.RootLifecycle != "Persistent" || instance.Spec.PowerState != "Unmanaged" ||
			instance.Spec.DeletionPolicy != "Retain" || instance.Metadata.Project != "demo-project" {
			t.Fatalf("unexpected defaults: %+v", instance)
		}
		encoded, err := json.Marshal(instance)
		if err != nil {
			t.Fatal(err)
		}
		roundTrip, err := Decode("", strings.NewReader(string(encoded)))
		if err != nil || !reflect.DeepEqual(set, roundTrip) {
			t.Fatalf("JSON round trip changed manifest: %+v, %v", roundTrip, err)
		}
	}
}

func TestNormalizeBlockYAML(t *testing.T) {
	const input = `# A comment with no deployment effect.
'apiVersion': incus-ops.io/v1alpha1
kind: Instance
metadata: {name: demo}
spec:
  allowRestart: false
  incus:
    type: 'container'
    description: |-
      first line
      second line
    profiles:
      - first
      - second
    config: {}
    devices:
      no: {type: disk, pool: local, source: external, path: /data}
`
	want, err := Decode("project", strings.NewReader(instanceFixture(
		`description: "first line\nsecond line", profiles: ["first", "second"], config: {}, devices: {"no": {type: "disk", pool: "local", source: "external", path: "/data"}}`,
		"allowRestart: false",
	)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode("project", strings.NewReader(input))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("block YAML changed the typed manifest: %+v, %v", got, err)
	}

	var source, rendered yaml.Node
	if err := yaml.Unmarshal([]byte(input), &source); err != nil {
		t.Fatal(err)
	}
	kyaml, err := renderKYAML(source.Content[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(kyaml, &rendered); err != nil {
		t.Fatal(err)
	}
	if err := validateNode(rendered.Content[0], 0, true); err != nil {
		t.Fatalf("rendered document is not strict KYAML: %v", err)
	}
}

func TestRejectInvalidManifest(t *testing.T) {
	const sentinel = "SYNTHETIC_SECRET_VALUE"
	base := instanceFixture("", "")
	tests := []struct {
		name, input, want string
	}{
		{"unknown version", strings.Replace(base, Version, "incus-ops.io/v9", 1), "unsupported apiVersion"},
		{"unknown kind", strings.Replace(base, `kind: "Instance"`, `kind: "Profile"`, 1), "unsupported manifest kind"},
		{"unknown field and redaction", instanceFixture(sentinel+`: "sample"`, ""), "unknown or duplicate"},
		{"case mismatch", strings.Replace(base, "apiVersion:", "APIVERSION:", 1), "unknown or duplicate"},
		{"repeated key", instanceFixture(`type: "container"`, ""), "duplicate mapping key"},
		{"duplicate JSON key", `{"apiVersion":"x","apiVersion":"y"}`, "duplicate mapping key"},
		{"anchor", instanceFixture(`config: &data {}`, ""), "anchors"},
		{"merge", instanceFixture(`<<: {}`, ""), "merges"},
		{"custom tag", instanceFixture(`description: !value "example"`, ""), "explicit tags"},
		{"nonstring key", instanceFixture(`config: {42: "a"}`, ""), "string key"},
		{"uppercase boolean", instanceFixture("", "allowRestart: TRUE"), "KYAML requires lowercase booleans"},
		{"mixed-case boolean", instanceFixture("", "allowRestart: False"), "KYAML requires lowercase booleans"},
		{"explicit null", instanceFixture(`config: null`, ""), "unsupported scalar"},
		{"wrong map type", instanceFixture(`config: {limits.cpu: 1}`, ""), "unexpected field type"},
		{"wrong device type", instanceFixture(`devices: {data: {readonly: true}}`, ""), "unexpected field type"},
		{"restore", instanceFixture(`restore: "snapshot"`, ""), "unknown or duplicate"},
		{"disk only", instanceFixture(`disk_only: false`, ""), "unknown or duplicate"},
		{"start", instanceFixture(`start: false`, ""), "unknown or duplicate"},
		{"runtime private fields", instanceFixture(`config: {volatile.uuid: "example"}`, ""), "unsupported instance config"},
		{"invalid OCI group", instanceFixture(`config: {oci.gid: "0"}`, ""), "OCI process GID"},
		{"nonnumeric OCI group", instanceFixture(`config: {oci.gid: "invalid"}`, ""), "OCI process GID"},
		{"out of range OCI group", instanceFixture(`config: {oci.gid: "4294967295"}`, ""), "OCI process GID"},
		{"invalid OCI user", instanceFixture(`config: {oci.uid: "0"}`, ""), "OCI process UID"},
		{"nonnumeric OCI user", instanceFixture(`config: {oci.uid: "invalid"}`, ""), "OCI process UID"},
		{"out of range OCI user", instanceFixture(`config: {oci.uid: "4294967295"}`, ""), "OCI process UID"},
		{"literal environment", instanceFixture(`config: {environment.API_KEY: "`+sentinel+`"}`, ""), "unsupported instance config"},
		{"secret on source", instanceFixture(`source: {type: "image", secret: "`+sentinel+`"}`, ""), "unknown or duplicate"},
		{"credential URL", instanceFixture(`source: {type: "image", protocol: "oci", alias: "demo", server: "https://test:`+sentinel+`@registry.example"}`, ""), "without credentials"},
		{"authored boot.autostart", instanceFixture(`config: {boot.autostart: "true"}`, `powerState: "Stopped"`), "boot.autostart is derived from powerState"},
		{"authored boot.autostart opt-out", instanceFixture(`config: {boot.autostart: "false"}`, ""), "boot.autostart is derived from powerState"},
		{"authored boot.autorestart", instanceFixture(`config: {boot.autorestart: "true"}`, ""), "boot.autorestart is derived from powerState"},
		{"authored boot.autostart.priority", instanceFixture(`config: {boot.autostart.priority: "10"}`, ""), "boot.autostart.priority is derived from powerState"},
		{"unsafe recreation", instanceFixture("", `updatePolicy: "RecreateRoot"`), "requires Disposable"},
		{"volume reference missing pool", instanceFixture("", `dependsOn: [{kind: "StorageVolume", name: "data"}]`), "valid pool"},
		{"self cycle", instanceFixture("", `dependsOn: [{kind: "Instance", name: "demo"}]`), "dependency cycle"},
		{"duplicate identity", base + base, "duplicate Instance identity"},
		{"invalid subsequent document", base + "---\nkind: [" + sentinel + "\n", "invalid YAML syntax"},
		{"oversize", strings.Repeat("x", MaxInputBytes+1), "exceeds"},
		{"ambiguous unquoted timestamp", instanceFixture(`description: 2026-12-01`, ""), "unsupported scalar"},
		{"alias", instanceFixture(`config: *other`, ""), "invalid YAML syntax"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			set, err := Decode("project", strings.NewReader(test.input))
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), sentinel) {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(set, Set{}) {
				t.Fatal("failed decode returned a partial set")
			}
		})
	}
}

func TestOCIGroupOverride(t *testing.T) {
	set, err := Decode("demo-project", strings.NewReader(instanceFixture(`config: {oci.gid: "65532", oci.uid: "4242"}`, "")))
	if err != nil {
		t.Fatal(err)
	}
	cfg := *set.Instances[0].Spec.Incus.Config
	if cfg["oci.gid"] != "65532" || cfg["oci.uid"] != "4242" {
		t.Fatalf("OCI identity overrides lost: %+v", cfg)
	}
	vm := strings.Replace(instanceFixture(`config: {oci.gid: "65532"}`, ""), `type: "container"`, `type: "virtual-machine"`, 1)
	if _, err := Decode("demo-project", strings.NewReader(vm)); err == nil {
		t.Fatal("OCI group override must not be accepted for VMs")
	}
	vmUID := strings.Replace(instanceFixture(`config: {oci.uid: "4242"}`, ""), `type: "container"`, `type: "virtual-machine"`, 1)
	if _, err := Decode("demo-project", strings.NewReader(vmUID)); err == nil {
		t.Fatal("OCI user override must not be accepted for VMs")
	}
}

func TestRejectConfigurationReferenceOnVM(t *testing.T) {
	vm := strings.Replace(instanceFixture("", `configurationRefs: [{name: "demo-cfg"}]`), `type: "container"`, `type: "virtual-machine"`, 1)
	cfg := `{apiVersion: "incus-ops.io/v1alpha1", kind: "Configuration", metadata: {name: "demo-cfg"}, spec: {env: {API_KEY: {value: "ok"}}}}`
	_, err := Decode("project", strings.NewReader(vm), strings.NewReader(cfg))
	if err == nil || !strings.Contains(err.Error(), "OCI container") {
		t.Fatalf("unexpected configuration reference error: %v", err)
	}
}

func TestRejectLegacySecretBindingSource(t *testing.T) {
	binding := `{apiVersion: "incus-ops.io/v1alpha1", kind: "SecretBinding", metadata: {name: "demo-binding"}, spec: {}}`
	_, err := Decode("project", strings.NewReader(binding))
	if err == nil || !strings.Contains(err.Error(), "unsupported manifest kind") {
		t.Fatalf("unexpected legacy binding error: %v", err)
	}
}

func TestImplicitVolumeDependencyCycle(t *testing.T) {
	instance := instanceFixture(`devices: {data: {type: "disk", pool: "local", source: "data", path: "/data"}}`, "")
	volume := `---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "StorageVolume",
  metadata: {
    name: "data",
  },
  spec: {
    pool: "local",
    dependsOn: [{
      kind: "Instance",
      name: "demo",
    }],
  },
}
`
	_, err := Decode("project", strings.NewReader(instance), strings.NewReader(volume))
	if err == nil || !strings.Contains(err.Error(), "dependency cycle") {
		t.Fatalf("unexpected dependency error: %v", err)
	}
}

func TestBootAutostartDefaults(t *testing.T) {
	const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	manifests := `
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: doppler}
spec:
  type: localFile
  localFile: {volume: ops-broker-tokens, directory: tokens}
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: {name: bound-cfg}
spec:
  env:
    API_KEY: {valueFrom: {secretRef: {provider: doppler, key: API_KEY}}}
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: {name: static-cfg}
spec:
  env:
    LOG_LEVEL: {value: info}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: unbound-v2}
spec:
  incus: {type: container}
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: running-v1}
spec:
  powerState: Running
  incus: {type: container}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: no-restart}
spec:
  restartOnCrash: false
  incus: {type: container}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: stopped-v2}
spec:
  powerState: Stopped
  incus: {type: container}
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: unmanaged-v1}
spec:
  incus: {type: container}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: static-bound}
spec:
  configurationRefs: [{name: static-cfg}]
  incus:
    type: container
    source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo/app@sha256:` + digest + `"}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: secret-bound}
spec:
  configurationRefs: [{name: bound-cfg}]
  incus:
    type: container
    source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo/app@sha256:` + digest + `"}
---
apiVersion: incus-ops.io/v1alpha3
kind: Instance
metadata: {name: oci-v3}
spec:
  incus:
    type: container
    source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo/app@sha256:` + digest + `"}
`
	set, err := DecodeRemovedCredentialForm("project", strings.NewReader(manifests))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DecodeSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"unbound-v2":   "true",
		"running-v1":   "true",
		"no-restart":   "false",
		"stopped-v2":   "",
		"unmanaged-v1": "",
		"static-bound": "true",
		"secret-bound": "false",
		"oci-v3":       "true",
	}
	for _, decoded := range []Set{set, restored} {
		for _, inst := range decoded.Instances {
			var got string
			if inst.Spec.Incus.Config != nil {
				got = (*inst.Spec.Incus.Config)["boot.autostart"]
			}
			if got != want[inst.Metadata.Name] {
				t.Fatalf("%s: boot.autostart = %q, want %q", inst.Metadata.Name, got, want[inst.Metadata.Name])
			}
			var restart string
			if inst.Spec.Incus.Config != nil {
				restart = (*inst.Spec.Incus.Config)["boot.autorestart"]
			}
			if wantRestart := map[string]string{"secret-bound": "false"}[inst.Metadata.Name]; restart != wantRestart {
				t.Fatalf("%s: boot.autorestart = %q, want %q", inst.Metadata.Name, restart, wantRestart)
			}
		}
	}

	rawJSON, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	var jsonRoundtrip Set
	if err := json.Unmarshal(rawJSON, &jsonRoundtrip); err != nil {
		t.Fatal(err)
	}
	for _, inst := range jsonRoundtrip.Instances {
		var got string
		if inst.Spec.Incus.Config != nil {
			got = (*inst.Spec.Incus.Config)["boot.autostart"]
		}
		if got != want[inst.Metadata.Name] {
			t.Fatalf("json roundtrip %s: boot.autostart = %q, want %q", inst.Metadata.Name, got, want[inst.Metadata.Name])
		}
	}

	implicitUnbound, err := Decode("project", strings.NewReader(`
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: unbound-v2}
spec:
  incus: {type: container}
`))
	if err != nil {
		t.Fatal(err)
	}
	implicitSnapshot, err := EncodeSnapshot(implicitUnbound)
	if err != nil {
		t.Fatal(err)
	}
	// A journal snapshot written before ADR-037 may still carry an authored
	// opt-out. Journal decoding drops it and derives the value again.
	legacy := bytes.Replace(implicitSnapshot, []byte(`"boot.autostart":"true"`), []byte(`"boot.autostart":"false","boot.autostart.priority":"5"`), 1)
	if bytes.Equal(legacy, implicitSnapshot) {
		t.Fatalf("snapshot does not carry the derived boot.autostart: %s", implicitSnapshot)
	}
	restoredLegacy, err := DecodeSnapshot(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if cfg := *restoredLegacy.Instances[0].Spec.Incus.Config; cfg["boot.autostart"] != "true" || cfg["boot.autostart.priority"] != "" {
		t.Fatalf("legacy snapshot config = %v, want derived boot.autostart only", cfg)
	}
	reencoded, err := EncodeSnapshot(restoredLegacy)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reencoded, implicitSnapshot) {
		t.Fatalf("legacy snapshot does not normalize to the derived snapshot:\nlegacy: %s\nwant: %s", reencoded, implicitSnapshot)
	}
}

func TestBootAutostartDefaultsForManagementRoles(t *testing.T) {
	digest := strings.Repeat("a", 64)
	manifests := managementRoleManifests(digest)
	set, err := DecodeRemovedCredentialForm("project", strings.NewReader(manifests))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DecodeSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := restored.PlanBootstrap(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []Instance{plan.Reconciler, plan.Broker} {
		if role.Spec.Incus.Config == nil || (*role.Spec.Incus.Config)["boot.autostart"] != "true" ||
			(*role.Spec.Incus.Config)["boot.autorestart"] != "true" {
			t.Fatalf("%s: config = %v, want boot.autostart and boot.autorestart true", role.Metadata.Name, role.Spec.Incus.Config)
		}
	}
}

func TestManagementIdentityIgnoresReleaseDerivedRestart(t *testing.T) {
	digest := strings.Repeat("a", 64)
	set, err := DecodeRemovedCredentialForm("project", strings.NewReader(managementRoleManifests(digest)))
	if err != nil {
		t.Fatal(err)
	}
	derived, err := set.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	// A release before ADR-037 derived only boot.autostart for the roles.
	for i := range set.Instances {
		if cfg := set.Instances[i].Spec.Incus.Config; cfg != nil && (*cfg)["boot.autorestart"] != "" {
			clone := maps.Clone(*cfg)
			delete(clone, "boot.autorestart")
			set.Instances[i].Spec.Incus.Config = &clone
		}
	}
	previous, err := set.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if derived != previous {
		t.Fatal("derived boot.autorestart changed the management identity")
	}
}

// managedRoleManifests is managementRoleManifests with its management
// credentials declared in a ManagementConfiguration (ADR-040).
func managedRoleManifests(digest string) string {
	manifests := managementRoleManifests(digest)
	for _, edit := range [][2]string{
		{"kind: SecretProvider\nmetadata: {name: reconcile-files}\nspec:\n  type: localFile\n  localFile: {volume: ops-reconcile-keys, directory: keys}\n",
			"kind: ManagementConfiguration\nmetadata: {name: incus-ops}\nspec:\n  volumes: {ops-reconcile-keys: {directory: keys}}\n" +
				"  incus:\n    clientCertificate: {valueFrom: {volumeRef: {volume: ops-reconcile-keys, key: incus-client.crt}}}\n" +
				"    clientKey: {valueFrom: {volumeRef: {volume: ops-reconcile-keys, key: incus-client.key}}}\n" +
				"  git:\n    token: {valueFrom: {volumeRef: {volume: ops-reconcile-keys, key: git-token}}}\n"},
		{"  credentials:\n    incusClientCertificate: {provider: reconcile-files, key: incus-client.crt}\n" +
			"    incusClientKey: {provider: reconcile-files, key: incus-client.key}\n" +
			"    gitToken: {provider: reconcile-files, key: git-token}\n", ""},
	} {
		if !strings.Contains(manifests, edit[0]) {
			panic("management fixture changed")
		}
		manifests = strings.Replace(manifests, edit[0], edit[1], 1)
	}
	return manifests
}

func managementRoleManifests(digest string) string {
	return `
apiVersion: incus-ops.io/v1alpha1
kind: Project
metadata: {name: project}
spec:
  incus:
    config:
      restricted: "true"
      features.storage.volumes: "true"
---
apiVersion: incus-ops.io/v1alpha1
kind: StoragePool
metadata: {name: local}
spec:
  incus: {driver: dir}
---
apiVersion: incus-ops.io/v1alpha1
kind: Network
metadata: {name: mgmt-net}
spec:
  type: bridge
  project: default
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: reconcile-files}
spec:
  type: localFile
  localFile: {volume: ops-reconcile-keys, directory: keys}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: doppler}
spec:
  type: localFile
  localFile: {volume: ops-broker-tokens, directory: tokens}
---
apiVersion: incus-ops.io/v1alpha1
kind: IncusOps
metadata: {name: incus-ops}
spec:
  reconcilerRef: {name: incus-ops-reconcile}
  brokerRef: {name: incus-ops-broker}
  brokerProviders: [doppler]
  credentials:
    incusClientCertificate: {provider: reconcile-files, key: incus-client.crt}
    incusClientKey: {provider: reconcile-files, key: incus-client.key}
    gitToken: {provider: reconcile-files, key: git-token}
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: incus-ops-reconcile}
spec:
  source:
    oci: {registry: "https://ghcr.io", repository: "sphr2k/incus-ops", digest: "sha256:` + digest + `"}
  networkRef: {kind: Network, name: mgmt-net}
  storagePool: local
  powerState: Running
  incus:
    type: container
    architecture: x86_64
    config:
      oci.entrypoint: /ko-app/incus-ops reconcile run
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: incus-ops-broker}
spec:
  source:
    oci: {registry: "https://ghcr.io", repository: "sphr2k/incus-ops", digest: "sha256:` + digest + `"}
  networkRef: {kind: Network, name: mgmt-net}
  storagePool: local
  powerState: Running
  incus:
    type: container
    architecture: x86_64
    config:
      oci.entrypoint: /ko-app/incus-ops broker run
`
}

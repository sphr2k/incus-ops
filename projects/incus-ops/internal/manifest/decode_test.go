package manifest

import (
	"encoding/json"
	"io"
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
		{"power conflict", instanceFixture(`config: {boot.autostart: "true"}`, `powerState: "Stopped"`), "conflicts"},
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

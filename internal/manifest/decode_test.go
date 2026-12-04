package manifest

import (
	"encoding/json"
	"io"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

const instanceHeader = `apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata:
  name: demo
spec:
  incus:
    type: container
`

func TestDocumentedExamples(t *testing.T) {
	doc, err := os.ReadFile("../../docs/architecture/MANIFESTS.md")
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
	if len(set.Instances) != 2 || len(set.StorageVolumes) != 1 || len(set.SecretBindings) != 1 {
		t.Fatal("expected documented container, VM, custom volume and binding")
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
}

func TestRoundTripAndPresence(t *testing.T) {
	for _, fields := range []string{"", "    profiles: []\n    config: {}\n    description: ''\n"} {
		set, err := Decode("demo-project", strings.NewReader(instanceHeader+fields))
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

func TestRejectInvalidManifest(t *testing.T) {
	const sentinel = "SYNTHETIC_SECRET_VALUE"
	tests := []struct {
		name, input, want string
	}{
		{"unknown version", strings.Replace(instanceHeader, Version, "demo/v9", 1), "unsupported apiVersion"},
		{"unknown kind", strings.Replace(instanceHeader, "kind: Instance", "kind: Profile", 1), "unsupported manifest kind"},
		{"unknown field and redaction", instanceHeader + "    " + sentinel + ": sample\n", "unknown or duplicate"},
		{"case mismatch", strings.Replace(instanceHeader, "apiVersion:", "APIVERSION:", 1), "unknown or duplicate"},
		{"repeated key", instanceHeader + "    type: container\n", "duplicate mapping key"},
		{"duplicate JSON key", `{"apiVersion":"x","apiVersion":"y"}`, "duplicate mapping key"},
		{"anchor", instanceHeader + "    config: &data {}\n", "anchors"},
		{"merge", instanceHeader + "    <<: {}\n", "merges"},
		{"custom tag", instanceHeader + "    description: !value example\n", "explicit tags"},
		{"nonstring key", instanceHeader + "    config: {42: a}\n", "string key"},
		{"explicit null", instanceHeader + "    config: null\n", "unsupported scalar"},
		{"wrong map type", instanceHeader + "    config: {limits.cpu: 1}\n", "unexpected field type"},
		{"wrong device type", instanceHeader + "    devices: {data: {readonly: true}}\n", "unexpected field type"},
		{"restore", instanceHeader + "    restore: snapshot\n", "unknown or duplicate"},
		{"disk only", instanceHeader + "    disk_only: false\n", "unknown or duplicate"},
		{"start", instanceHeader + "    start: false\n", "unknown or duplicate"},
		{"runtime private fields", instanceHeader + "    config: {volatile.uuid: 'example'}\n", "unsupported instance config"},
		{"literal environment", instanceHeader + "    config: {environment.API_KEY: " + sentinel + "}\n", "unsupported instance config"},
		{"secret on source", instanceHeader + "    source: {type: image, secret: " + sentinel + "}\n", "unknown or duplicate"},
		{"credential URL", instanceHeader + "    source: {type: image, protocol: oci, alias: demo, server: 'https://test:" + sentinel + "@registry.example'}\n", "without credentials"},
		{"power conflict", strings.Replace(instanceHeader, "spec:", "spec:\n  powerState: Stopped", 1) + "    config: {boot.autostart: 'true'}\n", "conflicts"},
		{"unsafe recreation", strings.Replace(instanceHeader, "spec:", "spec:\n  updatePolicy: RecreateRoot", 1), "requires Disposable"},
		{"volume reference missing pool", instanceHeader + "  dependsOn: [{kind: StorageVolume, name: data}]\n", "valid pool"},
		{"self cycle", instanceHeader + "  dependsOn: [{kind: Instance, name: demo}]\n", "dependency cycle"},
		{"duplicate identity", instanceHeader + "---\n" + instanceHeader, "duplicate Instance identity"},
		{"invalid subsequent document", instanceHeader + "---\nkind: [" + sentinel + "\n", "invalid YAML or JSON"},
		{"oversize", strings.Repeat("x", MaxInputBytes+1), "exceeds"},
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

func TestRejectBindingToVM(t *testing.T) {
	vm := strings.Replace(instanceHeader, "type: container", "type: virtual-machine", 1)
	binding := `apiVersion: incus-ops.io/v1alpha1
kind: SecretBinding
metadata: {name: demo-secrets}
spec:
  instanceRef: {kind: Instance, name: demo}
  provider: demo-provider
  env: [{name: API_KEY, key: DEMO_KEY}]
`
	_, err := Decode("project", strings.NewReader(vm), strings.NewReader(binding))
	if err == nil || !strings.Contains(err.Error(), "OCI container") {
		t.Fatalf("unexpected binding error: %v", err)
	}
}

func TestImplicitVolumeDependencyCycle(t *testing.T) {
	instance := instanceHeader + "    devices: {data: {type: disk, pool: local, source: data, path: /data}}\n"
	volume := `apiVersion: incus-ops.io/v1alpha1
kind: StorageVolume
metadata: {name: data}
spec:
  pool: local
  dependsOn: [{kind: Instance, name: demo}]
`
	_, err := Decode("project", strings.NewReader(instance), strings.NewReader(volume))
	if err == nil || !strings.Contains(err.Error(), "dependency cycle") {
		t.Fatalf("unexpected dependency error: %v", err)
	}
}

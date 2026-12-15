package manifest

import (
	"reflect"
	"strings"
	"testing"
)

const ingressInstanceTarget = `
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: app-target, project: prod }
spec:
  networkRef: { name: apps }
  incus:
    type: container
    source: { type: image, protocol: oci, server: https://ghcr.io, alias: example/app@sha256:` + mappingDigest + ` }
`

const ingressInstanceRoutes = `  http:
    hostname: app.example.test
    routes:
      api:
        auth: "None"
        instanceRef: { name: app-target, port: 8080 }
      app:
        auth: "None"
        rules:
          - matches: [{ path: { type: Exact, value: /health } }]
            backendRefs:
              - instanceRef: { name: app-target, port: 8080 }
                weight: 1
`

func TestIngressInstanceProjection(t *testing.T) {
	fixture := strings.Replace(ingressFixture(ingressHeader+ingressInstanceRoutes+ingressInstanceTarget),
		"  configurationRefs:", "  networkRef: { name: apps }\n  configurationRefs:", 1)
	filesAt := func(input string) map[string]string {
		t.Helper()
		set, err := Decode("prod", strings.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := EncodeSnapshot(set)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := DecodeSnapshot(raw)
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := set.CompileInstanceConfigurations()
		if err != nil {
			t.Fatal(err)
		}
		restoredCompiled, err := restored.CompileInstanceConfigurations()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(compiled, restoredCompiled) {
			t.Fatal("snapshot changed compiled projections")
		}
		return compiled[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}].StaticFiles[0].Files
	}
	const backend = "native/gateway.envoyproxy.io__Backend__default__app-app-target-8080.yaml"
	files := filesAt(fixture)
	if body := files[backend]; !strings.Contains(body, "app-target.incus") {
		t.Fatalf("generated backend missing expected DNS endpoint: %s", body)
	}
	for _, route := range []string{"api", "app"} {
		if body := files["native/gateway.networking.k8s.io__HTTPRoute__default__"+route+".yaml"]; !strings.Contains(body, "app-app-target-8080") {
			t.Fatalf("route %s did not reuse generated backend: %s", route, body)
		}
	}
	staticIP := strings.Replace(fixture, "  networkRef: { name: apps }\n  incus:", "  networkRef: { name: apps }\n  ipv4Address: 192.0.2.9\n  incus:", 1)
	if body := filesAt(staticIP)[backend]; !strings.Contains(body, "192.0.2.9") || strings.Contains(body, "app-target.incus") {
		t.Fatalf("generated backend did not prefer reserved address: %s", body)
	}
	updated := filesAt(strings.ReplaceAll(fixture, "port: 8080 }\n", "port: 8081 }\n"))
	if _, kept := updated[backend]; kept || updated["native/gateway.envoyproxy.io__Backend__default__app-app-target-8081.yaml"] == "" {
		t.Fatal("port change must replace the generated backend")
	}
	cases := []struct{ name, input, want string }{
		{"missing Instance", strings.ReplaceAll(fixture, "instanceRef: { name: app-target", "instanceRef: { name: missing"), "same-project Instance"},
		{"wrong network", strings.Replace(fixture, "name: apps", "name: another-network", 1), "share a managed network"},
		{"zero port", strings.Replace(fixture, "instanceRef: { name: app-target, port: 8080", "instanceRef: { name: app-target, port: 0", 1), "valid name, port"},
		{"both targets", strings.Replace(fixture, "instanceRef: { name: app-target, port: 8080 }", "instanceRef: { name: app-target, port: 8080 }\n        backendRef: { name: origin }", 1), "cannot be combined"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Decode("prod", strings.NewReader(c.input)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("expected %q, got %v", c.want, err)
			}
		})
	}
}

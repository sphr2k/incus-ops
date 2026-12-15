package manifest

import (
	"strings"
	"testing"
)

const mappingDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func mappingFixture(extra string) string {
	return `
apiVersion: incus-ops.io/v1alpha1
kind: ManifestMapping
metadata: { name: public-gateway, project: prod }
spec:
  match:
    - apiVersion: gateway.networking.k8s.io/v1
      kinds: [HTTPRoute]
      matchLabels: {incus-ops.io/target: public}
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: gateway-resources, project: prod }
spec:
  files:
    /dev/shm/envoy-gateway/resources:
      activation: Restart
      tree:
        native:
          manifestMappingRef: { name: public-gateway }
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
    source: { type: image, protocol: oci, server: https://ghcr.io, alias: envoy/gateway@sha256:` + mappingDigest + ` }
` + extra
}

func TestManifestMappingSameFileMapsOnlyForeignRoute(t *testing.T) {
	input := mappingFixture(`
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: app
  namespace: default
  labels: {incus-ops.io/target: public}
spec:
  parentRefs: [{ name: eg }]
`)
	set, err := Decode("prod", strings.NewReader(input))
	if err != nil {
		t.Fatalf("Decode failed: %v", err)
	}
	if len(set.Instances) != 1 || len(set.ForeignDocuments) != 1 || len(set.ManifestMappings) != 1 {
		t.Fatalf("unexpected classification: instances=%d foreign=%d mappings=%d",
			len(set.Instances), len(set.ForeignDocuments), len(set.ManifestMappings))
	}
	compiled, err := set.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	cfg := compiled[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}]
	if len(cfg.StaticFiles) != 1 || !cfg.StaticFiles[0].IsTree {
		t.Fatalf("expected one static tree, got %+v", cfg.StaticFiles)
	}
	files := cfg.StaticFiles[0].Files
	wantName := "gateway.networking.k8s.io__HTTPRoute__default__app.yaml"
	content, ok := files["native/"+wantName]
	if !ok || len(files) != 1 {
		t.Fatalf("unexpected mapped files: %+v", files)
	}
	if !strings.Contains(content, `"kind": "HTTPRoute"`) || !strings.Contains(content, `"name": "app"`) {
		t.Fatalf("mapped content missing route identity: %q", content)
	}
	if strings.Contains(content, `"kind": "Instance"`) {
		t.Fatal("native Instance leaked into mapped output")
	}
}

func TestManifestMappingRenderSourceSubstitutesPlatformIntoForeignRoute(t *testing.T) {
	files := []SourceFile{
		{Name: PlatformFile, Data: []byte("routeName: console\n")},
		{Name: "workload.yaml.gotmpl", Data: []byte(`
apiVersion: incus-ops.io/v1alpha1
kind: ManifestMapping
metadata: { name: public-gateway, project: prod }
spec:
  match:
    - apiVersion: gateway.networking.k8s.io/v1
      kinds: [HTTPRoute]
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: gateway-resources, project: prod }
spec:
  files:
    /dev/shm/envoy-gateway/resources:
      tree:
        native:
          manifestMappingRef: { name: public-gateway }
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
    source: { type: image, protocol: oci, server: https://ghcr.io, alias: envoy/gateway@sha256:` + mappingDigest + ` }
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: {{ .Platform.routeName }}
  namespace: default
spec: { parentRefs: [{ name: eg }] }
`)},
	}
	rendered, err := RenderSource(t.Context(), files)
	if err != nil {
		t.Fatalf("RenderSource failed: %v", err)
	}
	set, err := DecodeFiles("prod", rendered)
	if err != nil {
		t.Fatalf("Decode after render failed: %v", err)
	}
	if len(set.ForeignDocuments) != 1 || set.ForeignDocuments[0].Name != "console" {
		t.Fatalf("platform substitution missing: %+v", set.ForeignDocuments)
	}
	compiled, err := set.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	filesOut := compiled[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}].StaticFiles[0].Files
	content := filesOut["native/gateway.networking.k8s.io__HTTPRoute__default__console.yaml"]
	if !strings.Contains(content, `"name": "console"`) {
		t.Fatalf("rendered route name missing: %q", content)
	}
}

func TestManifestMappingLabelScopedConsumers(t *testing.T) {
	input := `
apiVersion: incus-ops.io/v1alpha1
kind: ManifestMapping
metadata: { name: public-gateway, project: prod }
spec:
  match:
    - apiVersion: gateway.networking.k8s.io/v1
      kinds: [HTTPRoute]
      matchLabels: {incus-ops.io/target: public}
---
apiVersion: incus-ops.io/v1alpha1
kind: ManifestMapping
metadata: { name: internal-gateway, project: prod }
spec:
  match:
    - apiVersion: gateway.networking.k8s.io/v1
      kinds: [HTTPRoute]
      matchLabels: {incus-ops.io/target: internal}
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: public-resources, project: prod }
spec:
  files:
    /dev/shm/public:
      tree:
        native: { manifestMappingRef: { name: public-gateway } }
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: { name: internal-resources, project: prod }
spec:
  files:
    /dev/shm/internal:
      tree:
        native: { manifestMappingRef: { name: internal-gateway } }
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: public-gw, project: prod }
spec:
  powerState: Running
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  configurationRefs: [{ name: public-resources }]
  incus:
    type: container
    source: { type: image, protocol: oci, server: https://ghcr.io, alias: envoy/gateway@sha256:` + mappingDigest + ` }
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: internal-gw, project: prod }
spec:
  powerState: Running
  rootLifecycle: Persistent
  updatePolicy: Manual
  deletionPolicy: Retain
  configurationRefs: [{ name: internal-resources }]
  incus:
    type: container
    source: { type: image, protocol: oci, server: https://ghcr.io, alias: envoy/gateway@sha256:` + mappingDigest + ` }
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: public-app
  namespace: default
  labels: {incus-ops.io/target: public}
spec: {}
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: internal-app
  namespace: default
  labels: {incus-ops.io/target: internal}
spec: {}
`
	set, err := Decode("prod", strings.NewReader(input))
	if err != nil {
		t.Fatalf("Decode failed: %v", err)
	}
	compiled, err := set.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	publicFiles := compiled[Identity{Kind: InstanceKind, Project: "prod", Name: "public-gw"}].StaticFiles[0].Files
	internalFiles := compiled[Identity{Kind: InstanceKind, Project: "prod", Name: "internal-gw"}].StaticFiles[0].Files
	if len(publicFiles) != 1 || publicFiles["native/gateway.networking.k8s.io__HTTPRoute__default__public-app.yaml"] == "" {
		t.Fatalf("public mapping files: %+v", publicFiles)
	}
	if len(internalFiles) != 1 || internalFiles["native/gateway.networking.k8s.io__HTTPRoute__default__internal-app.yaml"] == "" {
		t.Fatalf("internal mapping files: %+v", internalFiles)
	}

	unlabeled := input + `
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: { name: orphan, namespace: default }
spec: {}
`
	if _, err := Decode("prod", strings.NewReader(unlabeled)); err == nil || !strings.Contains(err.Error(), "matched no ManifestMapping") {
		t.Fatalf("expected unlabeled rejection, got %v", err)
	}

	ambiguous := strings.ReplaceAll(input, "incus-ops.io/target: public", "incus-ops.io/target: shared")
	ambiguous = strings.ReplaceAll(ambiguous, "incus-ops.io/target: internal", "incus-ops.io/target: shared")
	if _, err := Decode("prod", strings.NewReader(ambiguous)); err == nil || !strings.Contains(err.Error(), "matched multiple ManifestMappings") {
		t.Fatalf("expected ambiguous rejection, got %v", err)
	}
}

func TestManifestMappingCanonicalizesKeyOrder(t *testing.T) {
	a := mappingFixture(`
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: app
  namespace: default
  labels: {incus-ops.io/target: public}
spec:
  parentRefs: [{ name: eg }]
  hostnames: [app.example.test]
`)
	b := mappingFixture(`
---
kind: HTTPRoute
apiVersion: gateway.networking.k8s.io/v1
metadata:
  labels: {incus-ops.io/target: public}
  namespace: default
  name: app
spec:
  hostnames: [app.example.test]
  parentRefs: [{ name: eg }]
`)
	setA, err := Decode("prod", strings.NewReader(a))
	if err != nil {
		t.Fatal(err)
	}
	setB, err := Decode("prod", strings.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	compile := func(set Set) string {
		t.Helper()
		out, err := set.CompileInstanceConfigurations()
		if err != nil {
			t.Fatal(err)
		}
		files := out[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}].StaticFiles[0].Files
		name := "native/gateway.networking.k8s.io__HTTPRoute__default__app.yaml"
		content, ok := files[name]
		if !ok || len(files) != 1 {
			t.Fatalf("unexpected mapped files: %+v", files)
		}
		return content
	}
	if got, want := compile(setA), compile(setB); got != want {
		t.Fatalf("key reorder changed projection\nA=%q\nB=%q", got, want)
	}
}

func TestManifestMappingDeterministicFilenameIgnoresSourcePath(t *testing.T) {
	doc := `
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: app
  namespace: default
  labels: {incus-ops.io/target: public}
spec: { hostnames: [app.example.test] }
`
	setA, err := Decode("prod", strings.NewReader(mappingFixture("---\n"+doc)))
	if err != nil {
		t.Fatal(err)
	}
	// Relocate by decoding the same documents as separate readers.
	parts := strings.Split(mappingFixture(""), "---")
	native := strings.TrimSpace(parts[0]) + "\n---\n" + strings.TrimSpace(parts[1]) + "\n---\n" + strings.TrimSpace(parts[2])
	setB, err := Decode("prod", strings.NewReader(native), strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	compile := func(set Set) map[string]string {
		t.Helper()
		out, err := set.CompileInstanceConfigurations()
		if err != nil {
			t.Fatal(err)
		}
		return out[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}].StaticFiles[0].Files
	}
	a, b := compile(setA), compile(setB)
	if len(a) != 1 || len(b) != 1 {
		t.Fatalf("expected single mapped file each: %v %v", a, b)
	}
	for name, content := range a {
		if b[name] != content {
			t.Fatalf("relocation changed projection\nA[%s]=%q\nB[%s]=%q", name, content, name, b[name])
		}
	}
}

func TestManifestMappingSnapshotRestoresMappedStaticFiles(t *testing.T) {
	set, err := Decode("prod", strings.NewReader(mappingFixture(`
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: app
  namespace: default
  labels: {incus-ops.io/target: public}
spec: {}
`)))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatalf("EncodeSnapshot: %v", err)
	}
	restored, err := DecodeSnapshot(raw)
	if err != nil {
		t.Fatalf("DecodeSnapshot: %v", err)
	}
	if len(restored.ForeignDocuments) != 1 || len(restored.ManifestMappings) != 1 {
		t.Fatalf("snapshot lost mapping state: foreign=%d mappings=%d",
			len(restored.ForeignDocuments), len(restored.ManifestMappings))
	}
	compiled, err := restored.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	files := compiled[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}].StaticFiles[0].Files
	if files["native/gateway.networking.k8s.io__HTTPRoute__default__app.yaml"] == "" {
		t.Fatalf("restored compile missing mapped file: %+v", files)
	}
}

func TestManifestMappingValidationRejections(t *testing.T) {
	baseOK := mappingFixture(`
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: app
  namespace: default
  labels: {incus-ops.io/target: public}
spec: {}
`)
	if _, err := Decode("prod", strings.NewReader(baseOK)); err != nil {
		t.Fatalf("fixture must decode: %v", err)
	}

	cases := map[string]struct {
		mutate func(string) string
		want   string
	}{
		"unmatched foreign": {
			mutate: func(s string) string {
				return s + `
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: { name: other, namespace: default }
spec: {}
`
			},
			want: "matched no ManifestMapping",
		},
		"duplicate identities": {
			mutate: func(s string) string {
				s = strings.Replace(s,
					`match:
    - apiVersion: gateway.networking.k8s.io/v1
      kinds: [HTTPRoute]
      matchLabels: {incus-ops.io/target: public}`,
					`match:
    - apiVersion: gateway.networking.k8s.io/v1
      kinds: [HTTPRoute]
      matchLabels: {incus-ops.io/target: public}
    - apiVersion: gateway.networking.k8s.io/v1beta1
      kinds: [HTTPRoute]
      matchLabels: {incus-ops.io/target: public}`,
					1)
				return s + `
---
apiVersion: gateway.networking.k8s.io/v1beta1
kind: HTTPRoute
metadata:
  name: app
  namespace: default
  labels: {incus-ops.io/target: public}
spec: {}
`
			},
			want: "duplicate foreign document identity",
		},
		"bad mapping ref": {
			mutate: func(s string) string {
				return strings.Replace(s, "name: public-gateway }", "name: missing }", 1)
			},
			want: "manifestMappingRef",
		},
		"path collision": {
			mutate: func(s string) string {
				return strings.Replace(s,
					`files:
    /dev/shm/envoy-gateway/resources:
      activation: Restart
      tree:
        native:
          manifestMappingRef: { name: public-gateway }`,
					`files:
    /dev/shm/envoy-gateway/resources:
      activation: Restart
      tree:
        native:
          manifestMappingRef: { name: public-gateway }
    /dev/shm/envoy-gateway/resources/native:
      value: collide`,
					1)
			},
			want: "overlap",
		},
		"authored secret": {
			mutate: func(s string) string {
				return strings.Replace(s, "\n      matchLabels: {incus-ops.io/target: public}", "", 1) + `
---
apiVersion: v1
kind: Secret
metadata: { name: leaked }
data: { token: YQ== }
`
			},
			want: "Secret",
		},
		"secret in kinds": {
			mutate: func(s string) string {
				return strings.Replace(s,
					"apiVersion: gateway.networking.k8s.io/v1\n      kinds: [HTTPRoute]\n      matchLabels: {incus-ops.io/target: public}",
					"apiVersion: v1\n      kinds: [Secret]",
					1)
			},
			want: "Secret",
		},
		"live with mapping": {
			mutate: func(s string) string {
				return strings.Replace(s, "activation: Restart", "activation: Live", 1)
			},
			want: "live activation",
		},
		"mapping referenced twice": {
			mutate: func(s string) string {
				return strings.Replace(s,
					"native:\n          manifestMappingRef: { name: public-gateway }",
					"native:\n          manifestMappingRef: { name: public-gateway }\n        copy:\n          manifestMappingRef: { name: public-gateway }",
					1)
			},
			want: "exactly one tree entry",
		},
		"mapping referenced zero times": {
			mutate: func(s string) string {
				return strings.Replace(s,
					"native:\n          manifestMappingRef: { name: public-gateway }",
					"native: { value: nope }",
					1)
			},
			want: "exactly one tree entry",
		},
		"ungrouped v1 without kinds": {
			mutate: func(s string) string {
				return strings.Replace(s,
					"apiVersion: gateway.networking.k8s.io/v1\n      kinds: [HTTPRoute]\n      matchLabels: {incus-ops.io/target: public}",
					"apiVersion: v1",
					1)
			},
			want: "ungrouped apiVersion requires a nonempty kinds allowlist",
		},
		"invalid native still fails": {
			mutate: func(s string) string {
				return s + `
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: { name: broken, project: prod }
spec: { incus: { type: container }, powerState: Invalid }
`
			},
			want: "invalid instance powerState",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Decode("prod", strings.NewReader(tc.mutate(baseOK)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}

func TestManifestMappingRejectedCandidateDoesNotRequireMutatingAcceptedSet(t *testing.T) {
	accepted, err := Decode("prod", strings.NewReader(mappingFixture(`
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: app
  namespace: default
  labels: {incus-ops.io/target: public}
spec: { hostnames: [ok.example.test] }
`)))
	if err != nil {
		t.Fatal(err)
	}
	before, err := EncodeSnapshot(accepted)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Decode("prod", strings.NewReader(mappingFixture(`
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: { name: app, namespace: default }
spec: {}
`)))
	if err == nil {
		t.Fatal("expected unmatched candidate to fail")
	}
	after, err := EncodeSnapshot(accepted)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("rejected candidate mutated the accepted Set")
	}
	compiled, err := accepted.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	files := compiled[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}].StaticFiles[0].Files
	if !strings.Contains(files["native/gateway.networking.k8s.io__HTTPRoute__default__app.yaml"], "ok.example.test") {
		t.Fatalf("accepted projection changed: %+v", files)
	}
}

func TestManifestMappingProjectsSingletonFile(t *testing.T) {
	const document = `
---
apiVersion: example.test/v1
kind: StartupConfig
settings: { enabled: true }
`
	tmp := strings.Replace(mappingFixture(""),
		"apiVersion: gateway.networking.k8s.io/v1\n      kinds: [HTTPRoute]\n      matchLabels: {incus-ops.io/target: public}",
		"apiVersion: example.test/v1\n      kinds: [StartupConfig]", 1)
	tmp = strings.Replace(tmp, "/dev/shm/envoy-gateway/resources:\n      activation: Restart\n      tree:\n        native:\n          manifestMappingRef:",
		"/etc/example/startup.yaml:\n      manifestMappingRef:", 1)
	set, err := Decode("prod", strings.NewReader(tmp+document))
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
	compiled, err := restored.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	files := compiled[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}].StaticFiles
	if len(files) != 1 || files[0].IsTree || files[0].Target != "/etc/example/startup.yaml" ||
		!strings.Contains(files[0].Content, "StartupConfig") || strings.Contains(files[0].Content, "metadata") {
		t.Fatalf("expected native singleton at fixed path, got %#v", files)
	}
	for _, source := range []string{tmp, tmp + document + document} {
		if _, err := Decode("prod", strings.NewReader(source)); err == nil || !strings.Contains(err.Error(), "exactly one document") {
			t.Fatalf("expected singleton cardinality error, got %v", err)
		}
	}
	missingKind := strings.Replace(tmp, "      kinds: [StartupConfig]\n", "", 1) + document
	if _, err := Decode("prod", strings.NewReader(missingKind)); err == nil || !strings.Contains(err.Error(), "explicit matching kind") {
		t.Fatalf("expected explicit kind error, got %v", err)
	}
}

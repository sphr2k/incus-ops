package manifest

import (
	"bytes"
	"os"
	"path/filepath"

	"github.com/sphr2k/incus-ops/internal/policy"
	"reflect"
	"strings"
	"testing"
)

const ingressNative = `
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: { name: edge, namespace: default }
spec:
  gatewayClassName: eg
  listeners:
    - { name: https, protocol: HTTPS, port: 8443, hostname: "*.example.test" }
    - { name: http, protocol: HTTP, port: 8080 }
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata: { name: origin, namespace: default }
spec:
  endpoints:
    - ip: { address: "192.0.2.1", port: 8080 }
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: Backend
metadata: { name: ui, namespace: default }
spec:
  endpoints:
    - ip: { address: "192.0.2.2", port: 8080 }
`

func ingressFixture(objects string) string {
	return strings.Replace(mappingFixture(ingressNative+objects),
		"      kinds: [HTTPRoute]\n      matchLabels: {incus-ops.io/target: public}",
		"      kinds: [Gateway, HTTPRoute, GRPCRoute, TCPRoute, UDPRoute, TLSRoute]\n    - apiVersion: gateway.envoyproxy.io/v1alpha1", 1)
}

const ingressHeader = `
---
apiVersion: incus-ops.io/v1alpha1
kind: Ingress
metadata: { name: app, labels: { stack: edge } }
spec:
  manifestMappingRef: { name: public-gateway }
  listenerRef: { namespace: default, name: edge, sectionName: https }
`

const ingressOIDC = `  http:
    hostname: app.example.test
    routes:
      api:
        auth: "None"
        backendRef: { name: origin }
        requestTimeout: "15m"
        timeoutPolicyName: api-streaming
      ui:
        auth: browser
        rules:
          - matches:
              - path: { type: Exact, value: /oauth2/callback }
              - path: { type: PathPrefix, value: /ui }
            backendRefs:
              - { group: gateway.envoyproxy.io, kind: Backend, name: ui }
    authProfiles:
      browser:
        oidc:
          issuer: https://login.example.test
          authorizationEndpoint: https://login.example.test/auth
          tokenEndpoint: https://login.example.test/token
          clientID: test-client
          clientSecretRef: { name: oidc-client }
          sameSite: Lax
`

func TestIngressProjectionMatchesNativeAndSurvivesSnapshot(t *testing.T) {
	set, err := Decode("prod", strings.NewReader(ingressFixture(ingressHeader+ingressOIDC)))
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
	want := ingressFixture(`
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: { name: api, namespace: default, labels: { stack: edge } }
spec:
  parentRefs: [{ name: edge, sectionName: https }]
  hostnames: [app.example.test]
  rules:
    - matches: [{ path: { type: PathPrefix, value: / } }]
      filters: [{type: RequestHeaderModifier, requestHeaderModifier: {remove: [Cookie]}}]
      backendRefs: [{ group: gateway.envoyproxy.io, kind: Backend, name: origin }]
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: { name: ui, namespace: default, labels: { stack: edge } }
spec:
  parentRefs: [{ name: edge, sectionName: https }]
  hostnames: [app.example.test]
  rules:
    - matches:
        - path: { type: Exact, value: /oauth2/callback }
        - path: { type: PathPrefix, value: /ui }
      filters: [{type: RequestHeaderModifier, requestHeaderModifier: {remove: [Cookie]}}]
      backendRefs: [{ group: gateway.envoyproxy.io, kind: Backend, name: ui }]
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: BackendTrafficPolicy
metadata: { name: api-streaming, namespace: default, labels: { stack: edge } }
spec:
  targetRefs: [{ group: gateway.networking.k8s.io, kind: HTTPRoute, name: api }]
  timeout: { http: { requestTimeout: "15m" } }
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: SecurityPolicy
metadata: { name: browser, namespace: default, labels: { stack: edge } }
spec:
  targetRefs: [{ group: gateway.networking.k8s.io, kind: HTTPRoute, name: ui }]
  oidc:
    provider:
      issuer: https://login.example.test
      authorizationEndpoint: https://login.example.test/auth
      tokenEndpoint: https://login.example.test/token
    clientID: test-client
    clientSecret: { name: oidc-client }
    redirectURL: https://app.example.test/oauth2/callback
    cookieConfig: { sameSite: Lax }
`)
	native, err := Decode("prod", strings.NewReader(want))
	if err != nil {
		t.Fatal(err)
	}
	wantConfig, err := native.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	for name, input := range map[string]Set{"source": set, "snapshot": restored} {
		got, err := input.CompileInstanceConfigurations()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, wantConfig) {
			t.Fatalf("%s configuration differs from the native fixture\ngot: %#v\nwant: %#v", name, got, wantConfig)
		}
	}

	deleted, err := Decode("prod", strings.NewReader(ingressFixture("")))
	if err != nil {
		t.Fatal(err)
	}
	got, err := deleted.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	cfg := got[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}]
	if len(cfg.StaticFiles) != 1 || len(cfg.StaticFiles[0].Files) != 3 {
		t.Fatal("removing an Ingress should remove only its generated files")
	}
}

func TestIngressRejectsUnsafeCandidates(t *testing.T) {
	nativeRoute := `
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: { name: native }
spec:
  parentRefs: [{ name: edge, port: 8443 }]
  hostnames: ["*.example.test"]
`
	nativePolicy := `
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: SecurityPolicy
metadata: { name: inherited, namespace: default }
spec:
  targetRefs: [{ group: gateway.networking.k8s.io, kind: Gateway, name: edge }]
`
	forwardToUI := "          forwardTo: [{ route: ui, backendRef: { name: ui } }]\n"
	input := ingressFixture(ingressHeader + ingressOIDC)
	for _, test := range []struct{ name, input, want string }{
		{"unknown typed field", strings.Replace(input, "sameSite: Lax", "sameSITE: Lax", 1), `unknown field "http.authProfiles.browser.oidc.sameSITE"`},
		{"missing auth", strings.Replace(input, "auth: browser", "", 1), "explicit auth"},
		{"unknown auth", strings.Replace(input, "auth: browser", "auth: missing", 1), "unknown auth"},
		{"duplicate identity", input + ingressHeader + ingressOIDC, "duplicate or reserved Ingress"},
		{"duplicate claim", input + strings.Replace(ingressHeader+ingressOIDC, "name: app", "name: other", 1), "duplicate Ingress hostname"},
		{"both variants", input + "  tcp: { backendRef: { name: origin } }\n", "exactly one"},
		{"native wildcard collision", input + nativeRoute, "overlap an authored"},
		{"native default hostname collision", input + strings.Replace(nativeRoute, "  hostnames: [\"*.example.test\"]", "", 1), "overlap an authored"},
		{"native policy collision", input + nativePolicy, "conflicts with an Ingress auth binding"},
		{"missing backend", strings.Replace(input, "backendRef: { name: origin }", "backendRef: { name: missing }", 1), "must select a native Backend"},
		{"wrong project mapping", strings.Replace(input, "name: app, labels:", "name: app, project: other, labels:", 1), "same-project ManifestMapping"},
		{"label mismatch", strings.Replace(input, "kinds: [Gateway, HTTPRoute, GRPCRoute, TCPRoute, UDPRoute, TLSRoute]", "kinds: [Gateway, GRPCRoute]\n    - apiVersion: gateway.networking.k8s.io/v1\n      kinds: [HTTPRoute]\n      matchLabels: {stack: other}", 1), "only the selected ManifestMapping"},
		{"listener not HTTPS", strings.Replace(input, "sectionName: https", "sectionName: http", 1), "require an HTTPS listener"},
		{"explicit forwarding scope", input + strings.Replace(forwardToUI, "name: ui", "name: origin", 1), "must match the policy"},
		{"mirror destination", strings.Replace(input, "            backendRefs:", "            filters: [{type: RequestMirror, requestMirror: {backendRef: {name: origin}}}]\n            backendRefs:", 1) + forwardToUI, "cannot prove destinations"},
		{"TCP listener mismatch", ingressFixture(ingressHeader + "  tcp: { backendRef: { name: origin } }\n"), "compatible protocol"},
		{"UDP listener mismatch", ingressFixture(ingressHeader + "  udp: { backendRef: { name: origin } }\n"), "compatible protocol"},
		{"TLS listener mismatch", ingressFixture(ingressHeader + "  tlsPassthrough: { hostname: app.example.test, backendRef: { name: origin } }\n"), "compatible protocol"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Decode("prod", strings.NewReader(test.input))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want %q, got %v", test.want, err)
			}
		})
	}
	if _, err := Decode("prod", strings.NewReader(input+forwardToUI)); err != nil {
		t.Fatalf("exactly scoped token forwarding was rejected: %v", err)
	}
}

func TestIngressStandaloneFixture(t *testing.T) {
	source, err := os.ReadFile("../../.ci/ingress/source.yaml")
	if err != nil {
		t.Fatal(err)
	}
	set, err := Decode("fixture", bytes.NewReader(source))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(snapshot, []byte(fixtureEmail)) {
		t.Fatal("snapshot contains the materialized private claim")
	}
	set, err = DecodeSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	configs, err := set.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	config := configs[Identity{Kind: InstanceKind, Project: "fixture", Name: "gateway"}]
	if config.Binding == nil || len(config.Binding.Files) != 1 || len(config.SecretFiles) != 1 {
		t.Fatal("private claim must use one broker projection in the mapped gateway tree")
	}
	dir := os.Getenv("INCUS_OPS_INGRESS_FIXTURE_DIR")
	for _, mount := range config.SecretFiles {
		for path, content := range mount.StaticFiles {
			if strings.Contains(content, "fixture-values") || strings.Contains(content, fixtureEmail) {
				t.Fatalf("private claim escaped to a mapped document %q", path)
			}
			writeIngressFixture(t, dir, path, content)
		}
		for path, projection := range mount.SecretFiles {
			plan, err := projection.Plan()
			if err != nil {
				t.Fatal(err)
			}
			content, err := plan.RenderStructured(func(_ string, input policy.Projection) (string, error) {
				doppler := input.Source.Doppler
				if doppler == nil || doppler.Provider != "fixture-values" || input.Key != "JWT_AUDIENCE" ||
					input.Pointer != "/allowedEmail" {
					t.Fatalf("unexpected JWT secret input: %+v", input)
				}
				return fixtureEmail, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(path, "/jwt-policy.yaml") || !strings.Contains(content, fixtureEmail) {
				t.Fatal("the generated policy did not consume the private claim")
			}
			writeIngressFixture(t, dir, path, content)
		}
	}
}

const fixtureEmail = "allowed@example.test"

func writeIngressFixture(t *testing.T, dir, path, content string) {
	t.Helper()
	if dir == "" {
		return
	}
	target := filepath.Join(dir, strings.TrimPrefix(path, "/fixture/resources/"))
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestIngressPrivatePolicyRequiresAnExactProjection(t *testing.T) {
	source, err := os.ReadFile("../../.ci/ingress/source.yaml")
	if err != nil {
		t.Fatal(err)
	}
	good := string(source)
	ref := "        jwt-policy.yaml:\n          ingressPolicyRef: {name: metrics, policy: metrics-jwt}\n"
	for _, test := range []struct{ name, input, want string }{
		{"missing projection", strings.Replace(good, ref, "", 1), "private policy requires an ingressPolicyRef"},
		{"duplicate projection", strings.Replace(good, ref, ref+strings.Replace(ref, "jwt-policy.yaml", "duplicate.yaml", 1), 1), "exactly once"},
		{"unknown policy", strings.Replace(good, "policy: metrics-jwt}", "policy: other}", 1), "must project a private policy"},
		{"misplaced projection", strings.Replace(good, ref, "    /elsewhere:\n      tree:\n"+ref, 1), "same Configuration tree"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Decode("fixture", strings.NewReader(test.input))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want %q, got %v", test.want, err)
			}
		})
	}
}

func TestIngressIsolatesOIDCCookiesAcrossListeners(t *testing.T) {
	public := strings.Replace(ingressHeader, "name: app,", "name: public,", 1)
	public = strings.Replace(public, "sectionName: https", "sectionName: other", 1)
	input := ingressFixture(ingressHeader + ingressOIDC + public + `  http:
    hostname: app.example.test
    routes:
      public:
        auth: "None"
        backendRef: { name: origin }
`)
	input = strings.Replace(input, "    - { name: http,", "    - { name: other, protocol: HTTPS, port: 9443 }\n    - { name: http,", 1)
	set, err := Decode("prod", strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	configs, err := set.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	gateway := configs[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}]
	route := gateway.StaticFiles[0].Files["native/gateway.networking.k8s.io__HTTPRoute__default__public.yaml"]
	if !strings.Contains(route, `"Cookie"`) {
		t.Fatal("public route on the second listener does not remove shared hostname cookies")
	}
}

func compiledIngressRoute(t *testing.T, input, name string) string {
	t.Helper()
	set, err := Decode("prod", strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	configs, err := set.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	gateway := configs[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}]
	return gateway.StaticFiles[0].Files["native/gateway.networking.k8s.io__HTTPRoute__default__"+name+".yaml"]
}

func TestIngressForwardingMayCoverASubsetOfASharedProfile(t *testing.T) {
	forwardToUI := "          forwardTo: [{ route: ui, backendRef: { name: ui } }]\n"
	// api shares the OIDC session but is not granted the token.
	input := ingressFixture(ingressHeader + strings.Replace(ingressOIDC, `auth: "None"`, "auth: browser", 1) + forwardToUI)
	if route := compiledIngressRoute(t, input, "api"); !strings.Contains(route, `"Authorization"`) {
		t.Fatal("ungranted sibling route does not remove the forwarded access token")
	}
	if route := compiledIngressRoute(t, input, "ui"); strings.Contains(route, `"Authorization"`) {
		t.Fatal("granted route removes its forwarded access token")
	}
}

func TestIngressForwardingAllowsLocalRedirectRules(t *testing.T) {
	redirect := `        rules:
          - matches: [{ path: { type: Exact, value: / } }]
            filters: [{ type: RequestRedirect, requestRedirect: { path: { type: ReplaceFullPath, replaceFullPath: /ui }, statusCode: 302 } }]
          - matches:`
	input := strings.Replace(ingressOIDC, "        rules:\n          - matches:", redirect, 1)
	input = ingressFixture(ingressHeader + input + "          forwardTo: [{ route: ui, backendRef: { name: ui } }]\n")
	route := compiledIngressRoute(t, input, "ui")
	if strings.Count(route, `"Authorization"`) != 0 {
		t.Fatal("a local redirect or the granted rule removes the token")
	}
	// A redirect that also names a backend is not local.
	bad := strings.Replace(input, "statusCode: 302 } }]", "statusCode: 302 } }]\n            backendRefs: [{ group: gateway.envoyproxy.io, kind: Backend, name: origin }]", 1)
	if _, err := Decode("prod", strings.NewReader(bad)); err == nil || !strings.Contains(err.Error(), "cannot prove destinations") {
		t.Fatalf("redirect with a backend must not count as local, got %v", err)
	}
}

func TestIngressSecurityPolicyRef(t *testing.T) {
	spec := `  http:
    hostname: app.example.test
    routes:
      api:
        auth: scoped
        backendRef: { name: origin }
      other:
        auth: "None"
        backendRef: { name: origin }
    authProfiles:
      scoped:
        securityPolicyRef: { name: scoped-policy }
`
	policy := func(body string) string {
		return `
---
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: SecurityPolicy
metadata: { name: scoped-policy, namespace: default }
spec:
` + body
	}
	exact := "  targetRefs: [{ group: gateway.networking.k8s.io, kind: HTTPRoute, name: api }]\n  jwt: { optional: true, providers: [] }\n"
	build := func(extra string) string { return ingressFixture(ingressHeader + spec + extra) }
	if _, err := Decode("prod", strings.NewReader(build(policy(exact)))); err != nil {
		t.Fatalf("exactly targeted SecurityPolicy reference was rejected: %v", err)
	}
	if route := compiledIngressRoute(t, build(policy(exact)), "api"); route == "" {
		t.Fatal("route missing")
	}
	for _, test := range []struct{ name, input, want string }{
		{"missing policy", build(""), "must select a native SecurityPolicy"},
		{"extra route target", build(policy(strings.Replace(exact, "name: api }]", "name: api }, { group: gateway.networking.k8s.io, kind: HTTPRoute, name: other }]", 1))), "exactly the routes"},
		{"missing route target", build(policy("  targetRefs: []\n")), "exactly the routes"},
		{"gateway target", build(policy("  targetRefs: [{ group: gateway.networking.k8s.io, kind: Gateway, name: edge }]\n")), "exactly the routes"},
		{"selectors", build(policy(exact + "  targetSelectors: [{ group: gateway.networking.k8s.io, kind: HTTPRoute, matchLabels: {a: b} }]\n")), "targetSelectors"},
		{"oidc", build(policy(exact + "  oidc: {}\n")), "cannot use oidc"},
		{"profile plus built-in kind", strings.Replace(build(policy(exact)), "securityPolicyRef: { name: scoped-policy }", "securityPolicyRef: { name: scoped-policy }\n        mtls: {}", 1), "excludes other profile kinds"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Decode("prod", strings.NewReader(test.input))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want %q, got %v", test.want, err)
			}
		})
	}
}

func TestIngressIdentityProviderBackendRef(t *testing.T) {
	oidc := IngressOIDC{Issuer: "https://login.example.test", AuthorizationEndpoint: "https://login.example.test/auth",
		TokenEndpoint: "https://login.example.test/token", ClientID: "client", ClientSecretRef: NamedReference{Name: "secret"}}
	spec, err := oidc.nativeSpec("app.example.test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := spec["provider"].(map[string]any)["backendRefs"]; ok {
		t.Fatal("OIDC provider without backendRef emitted backendRefs")
	}
	oidc.BackendRef = &IngressBackendRef{Name: "login", Port: 5556}
	if spec, err = oidc.nativeSpec("app.example.test", nil, nil); err != nil {
		t.Fatal(err)
	}
	provider := spec["provider"].(map[string]any)
	refs, _ := provider["backendRefs"].([]any)
	if len(refs) != 1 || refs[0].(map[string]any)["name"] != "login" || refs[0].(map[string]any)["port"] != 5556 ||
		refs[0].(map[string]any)["kind"] != "Backend" || provider["tokenEndpoint"] != oidc.TokenEndpoint {
		t.Fatalf("OIDC backendRef not translated: %#v", provider)
	}
	oidc.BackendRef = &IngressBackendRef{Name: "Not_A_Host"}
	if _, err := oidc.nativeSpec("app.example.test", nil, nil); err == nil {
		t.Fatal("invalid OIDC backendRef admitted")
	}

	jwt := IngressJWT{Issuer: "https://login.example.test", Audiences: []string{"aud"},
		JWKSURI: "https://login.example.test/keys", TokenHeader: "Authorization", BackendRef: &IngressBackendRef{Name: "login"}}
	body := map[string]any{}
	if _, err := jwt.addNativeSpec("metrics", body); err != nil {
		t.Fatal(err)
	}
	remote := body["jwt"].(map[string]any)["providers"].([]map[string]any)[0]["remoteJWKS"].(map[string]any)
	if refs, _ := remote["backendRefs"].([]any); len(refs) != 1 || remote["uri"] != jwt.JWKSURI ||
		refs[0].(map[string]any)["name"] != "login" {
		t.Fatalf("JWT backendRef not translated: %#v", remote)
	}
	jwt.BackendRef = &IngressBackendRef{Name: "login", Port: 70000}
	if _, err := jwt.addNativeSpec("metrics", map[string]any{}); err == nil {
		t.Fatal("invalid JWT backendRef admitted")
	}
}

func TestIngressOIDCBackendRefDecodes(t *testing.T) {
	input := ingressFixture(ingressHeader + strings.Replace(ingressOIDC,
		"          tokenEndpoint: https://login.example.test/token\n",
		"          tokenEndpoint: https://login.example.test/token\n          backendRef: { name: login, port: 5556 }\n", 1))
	set, err := Decode("prod", strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	configs, err := set.CompileInstanceConfigurations()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for name, content := range configs[Identity{Kind: InstanceKind, Project: "prod", Name: "gateway"}].StaticFiles[0].Files {
		if strings.Contains(name, "SecurityPolicy") && strings.Contains(content, `"backendRefs"`) && strings.Contains(content, `"login"`) {
			found = true
		}
	}
	if !found {
		t.Fatal("compiled SecurityPolicy lacks the OIDC backendRef")
	}
}

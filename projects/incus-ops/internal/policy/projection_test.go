package policy

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestProjectionPointerBase64AndStructuredDeterministicRendering(t *testing.T) {
	// Scalar + RFC 6901 JSON Pointer + Base64
	p := Projection{
		Key:      "AUTH_JSON",
		Pointer:  "/auth/client~1secret",
		Encoding: EncodingBase64,
	}
	plan, err := p.Plan()
	if err != nil || !slices.Equal(plan.Keys, []string{"AUTH_JSON"}) {
		t.Fatalf("unexpected plan: %v, %v", plan.Keys, err)
	}
	got, err := plan.Render(map[string]string{
		"AUTH_JSON": `{"auth":{"client/secret":"s3cr3t:value"}}`,
	})
	if err != nil || got != base64.StdEncoding.EncodeToString([]byte("s3cr3t:value")) {
		t.Fatalf("pointer+base64 render failed: got=%q err=%v", got, err)
	}
	// Non-string leaf must fail closed (no implicit conversion).
	if _, err := plan.Render(map[string]string{"AUTH_JSON": `{"auth":{"client/secret":123}}`}); err == nil {
		t.Fatal("accepted non-string JSON pointer leaf")
	}
	// Missing pointer must fail closed.
	if _, err := plan.Render(map[string]string{"AUTH_JSON": `{"auth":{}}`}); err == nil {
		t.Fatal("accepted missing JSON pointer leaf")
	}
	// Invalid pointer syntax must fail at Plan().
	bad := Projection{Key: "AUTH_JSON", Pointer: "no-leading-slash"}
	if _, err := bad.Plan(); err == nil {
		t.Fatal("accepted invalid JSON pointer")
	}

	// Structured YAML document with secret + certificate + literal escape; string stays string.
	body, _ := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"data": map[string]any{
			"token":   map[string]any{"$input": "in_0"},
			"tls.crt": map[string]any{"$input": "in_1"},
		},
		"escaped": map[string]any{
			"$literal": map[string]any{"valueFrom": "not-an-expression"},
		},
	})
	sp := Projection{
		Structured: &StructuredProjection{
			Format: FormatYAML,
			Body:   body,
			Inputs: map[string]Projection{
				"in_0": {Key: "TOKEN", Encoding: EncodingUTF8},
				"in_1": {Certificate: &CertificateSource{Name: "edge-wildcard", Part: CertificateChain}, Encoding: EncodingBase64},
			},
		},
	}
	splan, err := sp.Plan()
	if err != nil {
		t.Fatalf("structured plan failed: %v", err)
	}
	rendered, err := splan.RenderStructured(func(id string, sub Projection) (string, error) {
		subPlan, err := sub.Plan()
		if err != nil {
			return "", err
		}
		if sub.Certificate != nil {
			return subPlan.RenderCertificate("-----BEGIN CERT-----")
		}
		// Value looks like YAML boolean/mapping; must remain a string!
		return subPlan.Render(map[string]string{"TOKEN": "true"})
	})
	if err != nil {
		t.Fatalf("structured render failed: %v", err)
	}
	if !strings.Contains(rendered, `"token": "true"`) && !strings.Contains(rendered, `token: "true"`) {
		t.Fatalf("resolved string 'true' was not preserved as YAML string:\n%s", rendered)
	}
	if !strings.Contains(rendered, `"valueFrom": "not-an-expression"`) && !strings.Contains(rendered, "valueFrom: not-an-expression") {
		t.Fatalf("escaped literal was not emitted verbatim:\n%s", rendered)
	}
}

func TestValidSecretFileAllowsArbitraryPathsAndBlocksReserved(t *testing.T) {
	for _, ok := range []string{
		"/run/incus-ops/secrets/db",
		"/run/app/password",
		"/etc/app/tls/tls.crt",
		"/etc/envoy-gateway/resources/oidc-secret.yaml",
	} {
		if !ValidSecretFile(ok) {
			t.Fatalf("expected valid secret file path: %s", ok)
		}
	}
	for _, bad := range []string{
		"/",
		"relative/path",
		"/etc/../passwd",
		"/ops-init/bin",
		"/ops-socket/s.sock",
		"/proc/self/environ",
		"/sys/fs/cgroup",
		"/dev/null",
	} {
		if ValidSecretFile(bad) {
			t.Fatalf("expected invalid secret file path: %s", bad)
		}
	}
}

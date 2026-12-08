//go:build linux || darwin

package broker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type staticProvider map[string]string

func (p staticProvider) Resolve(_ context.Context, keys []string) (map[string]string, error) {
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		v, ok := p[k]
		if !ok {
			return nil, ErrSecretMissing
		}
		out[k] = v
	}
	return out, nil
}

func TestBrokerMaterializeLiveOnlyAndCertificateExportGeneration(t *testing.T) {
	certDir := t.TempDir()
	genDir := filepath.Join(certDir, "edge-wildcard", "gen-0001")
	if err := os.MkdirAll(genDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "edge-wildcard", "current"), []byte("gen-0001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(genDir, "chain.pem"), []byte("CERT-GEN-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(genDir, "key.pem"), []byte("KEY-GEN-1"), 0o600); err != nil {
		t.Fatal(err)
	}

	resolver := NewResolver(staticProvider{
		"DB_PASS":   "db-secret",
		"OIDC_JSON": `{"client":{"secret":"oidc-secret"}}`,
	})
	resolver.certExportDir = certDir

	dbProj := policy.Projection{Key: "DB_PASS"}
	tlsBody, _ := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"data": map[string]any{
			"tls.crt": map[string]any{"$input": "in_0"},
			"tls.key": map[string]any{"$input": "in_1"},
			"oidc":    map[string]any{"$input": "in_2"},
		},
	})
	tlsProj := policy.Projection{
		Structured: &policy.StructuredProjection{
			Format: policy.FormatYAML,
			Body:   tlsBody,
			Inputs: map[string]policy.Projection{
				"in_0": {Certificate: &policy.CertificateSource{Name: "edge-wildcard", Part: policy.CertificateChain}, Encoding: policy.EncodingBase64},
				"in_1": {Certificate: &policy.CertificateSource{Name: "edge-wildcard", Part: policy.CertificatePrivateKey}, Encoding: policy.EncodingBase64},
				"in_2": {Key: "OIDC_JSON", Pointer: "/client/secret", Encoding: policy.EncodingBase64},
			},
		},
	}

	dbSel := dbProj.Selector()
	tlsSel := tlsProj.Selector()
	binding, err := resolver.bindOutputs(
		"b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		1,
		map[string]string{"DB_PASS": dbSel},
		map[string]string{
			"/run/app/db":                           dbSel,
			"/etc/envoy-gateway/resources/tls.yaml": tlsSel,
		},
		map[string]policy.Projection{
			dbSel:  dbProj,
			tlsSel: tlsProj,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	binding.fileActivations = map[string]string{
		"/run/app/db":                           policy.ActivationRestart,
		"/etc/envoy-gateway/resources/tls.yaml": policy.ActivationLive,
	}

	// POST /v1/materialize must return ONLY Live files, never Env or Restart files.
	req := httptest.NewRequest(http.MethodPost, "http://unix"+policy.MaterializePath, strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	binding.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("materialize failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	res, err := policy.DecodeResolution(rec.Body.Bytes())
	if err != nil {
		t.Fatalf("decode materialize response: %v", err)
	}
	if len(res.Env) != 0 || len(res.Files) != 1 {
		t.Fatalf("materialize leaked non-Live outputs: env=%v files=%v", res.Env, res.Files)
	}
	rendered := res.Files["/etc/envoy-gateway/resources/tls.yaml"]
	wantCert := base64.StdEncoding.EncodeToString([]byte("CERT-GEN-1"))
	wantKey := base64.StdEncoding.EncodeToString([]byte("KEY-GEN-1"))
	wantOIDC := base64.StdEncoding.EncodeToString([]byte("oidc-secret"))
	if !strings.Contains(rendered, wantCert) || !strings.Contains(rendered, wantKey) || !strings.Contains(rendered, wantOIDC) {
		t.Fatalf("structured materialize output missing expected base64 fields:\n%s", rendered)
	}

	// Revocation must immediately deny /v1/materialize.
	binding.Revoke()
	rec2 := httptest.NewRecorder()
	binding.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "http://unix"+policy.MaterializePath, strings.NewReader("{}")))
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("revoked binding allowed materialize: status=%d", rec2.Code)
	}
}

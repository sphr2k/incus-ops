package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

func TestReadbackWorkflowClaims(t *testing.T) {
	const workflow = "owner/repo/.github/workflows/management-promotion.yml@refs/heads/main"
	valid := workflowClaims{"123", workflow, "refs/heads/main", "workflow_run", "github-hosted"}
	if !valid.permits("123", workflow) {
		t.Fatal("expected trusted workflow to be permitted")
	}
	for name, modify := range map[string]func(*workflowClaims){
		"repository": func(c *workflowClaims) { c.RepositoryID = "456" },
		"workflow":   func(c *workflowClaims) { c.WorkflowRef = "other" },
		"branch":     func(c *workflowClaims) { c.Ref = "refs/heads/other" },
		"event":      func(c *workflowClaims) { c.Event = "pull_request_target" },
		"runner":     func(c *workflowClaims) { c.Runner = "self-hosted" },
	} {
		t.Run(name, func(t *testing.T) {
			claims := valid
			modify(&claims)
			if claims.permits("123", workflow) {
				t.Fatal("unexpected permission")
			}
		})
	}
}

func TestReadbackRequiresVerifiedOIDCToken(t *testing.T) {
	const audience = "readback"
	const workflow = "owner/repo/.github/workflows/management-promotion.yml@refs/heads/main"
	valid := workflowClaims{"123", workflow, "refs/heads/main", "workflow_dispatch", "github-hosted"}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	verifier := oidc.NewVerifier(actionsIssuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, &oidc.Config{
		ClientID: audience, SupportedSigningAlgs: []string{oidc.RS256},
	})
	handler := managementReadbackHandler(verifier, nil, "123", workflow)
	for _, test := range []struct {
		name, audience string
		expiry         time.Duration
		repository     string
		status         int
	}{
		{"wrong audience", "other", time.Minute, "123", http.StatusUnauthorized},
		{"expired", audience, -time.Minute, "123", http.StatusUnauthorized},
		{"wrong repository", audience, time.Minute, "456", http.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			claims := valid
			claims.RepositoryID = test.repository
			signed, err := jwt.Signed(signer).Claims(jwt.Claims{
				Issuer: actionsIssuer, Subject: "test",
				Audience: jwt.Audience{test.audience}, Expiry: jwt.NewNumericDate(time.Now().Add(test.expiry)),
			}).Claims(claims).Serialize()
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "/management", nil)
			req.Header.Set("Authorization", "Bearer "+signed)
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			if res.Code != test.status {
				t.Fatalf("got %d, want %d", res.Code, test.status)
			}
		})
	}
}

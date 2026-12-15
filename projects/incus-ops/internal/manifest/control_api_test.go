package manifest

import (
	"strings"
	"testing"
)

const controlAPIBlock = `  controlAPI:
    port: 9443
    oidc:
      - name: dex-admins
        issuer: https://dex.example.org
        audience: incus-ops
        role: admin
        deviceClientID: incus-ops
        claims:
          groups: [admins, admins]
      - name: github-readback
        issuer: https://token.actions.githubusercontent.com
        audience: incus-ops-control
        role: readonly
        claims:
          repository: [example/deployment]
          ref: [refs/heads/main]
    clientCertificates:
      - name: break-glass
        fingerprint: ` + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" + `
        role: admin
`

func withControlAPI(block string) string {
	manifests := managementRoleManifests(strings.Repeat("a", 64))
	anchor := "    gitToken: {provider: reconcile-files, key: git-token}\n"
	return strings.Replace(manifests, anchor, anchor+block, 1)
}

func TestControlAPIDeclarationIsValidatedAndLeavesTheManagementIdentity(t *testing.T) {
	plain, err := Decode("project", strings.NewReader(withControlAPI("")))
	if err != nil {
		t.Fatal(err)
	}
	declared, err := Decode("project", strings.NewReader(withControlAPI(controlAPIBlock)))
	if err != nil {
		t.Fatal(err)
	}
	spec := declared.IncusOps.Spec.ControlAPI
	if spec == nil || spec.ListenPort() != 9443 || len(spec.OIDC[0].Claims["groups"]) != 1 ||
		spec.ClientCertificates[0].Fingerprint != strings.Repeat("a", 64) {
		t.Fatalf("normalized declaration: %+v", spec)
	}
	before, err := plain.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	after, err := declared.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("declaring the control API changed the management identity, which would force a role handoff")
	}
}

func TestControlAPIRejectsUnrestrictedOrInvalidTrust(t *testing.T) {
	for name, block := range map[string]string{
		"no rules": "  controlAPI: {port: 9443}\n",
		"issuer without claims": `  controlAPI:
    oidc:
      - {name: open, issuer: "https://token.actions.githubusercontent.com", audience: x, role: readonly, claims: {}}
`,
		"wildcard claim": `  controlAPI:
    oidc:
      - {name: open, issuer: "https://issuer.example", audience: x, role: readonly, claims: {sub: ["*"]}}
`,
		"http issuer": `  controlAPI:
    oidc:
      - {name: plain, issuer: "http://issuer.example", audience: x, role: readonly, claims: {sub: [a]}}
`,
		"unknown role": `  controlAPI:
    clientCertificates:
      - {name: c, fingerprint: "` + strings.Repeat("b", 64) + `", role: owner}
`,
		"short fingerprint": `  controlAPI:
    clientCertificates:
      - {name: c, fingerprint: "abc", role: admin}
`,
		"duplicate names": `  controlAPI:
    oidc:
      - {name: same, issuer: "https://issuer.example", audience: x, role: readonly, claims: {sub: [a]}}
    clientCertificates:
      - {name: same, fingerprint: "` + strings.Repeat("b", 64) + `", role: admin}
`,
		"privileged port": `  controlAPI:
    port: 443
    clientCertificates:
      - {name: c, fingerprint: "` + strings.Repeat("b", 64) + `", role: admin}
`,
	} {
		if _, err := Decode("project", strings.NewReader(withControlAPI(block))); err == nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestControlAPINormalizeRejectsEachInvalidRule(t *testing.T) {
	fp := strings.Repeat("b", 64)
	valid := func() ControlAPISpec {
		return ControlAPISpec{
			OIDC: []ControlOIDCRule{{Name: "r", Issuer: "https://issuer.example", Audience: "x", Role: "readonly",
				Claims: map[string][]string{"sub": {"a"}}}},
			ClientCertificates: []ControlClientCertificate{{Name: "c", Fingerprint: fp, Role: "admin"}},
		}
	}
	base := valid()
	if err := base.normalize(); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	for name, mutate := range map[string]func(*ControlAPISpec){
		"no rules":          func(s *ControlAPISpec) { s.OIDC, s.ClientCertificates = nil, nil },
		"no claims":         func(s *ControlAPISpec) { s.OIDC[0].Claims = nil },
		"empty claim":       func(s *ControlAPISpec) { s.OIDC[0].Claims = map[string][]string{"sub": {}} },
		"wildcard":          func(s *ControlAPISpec) { s.OIDC[0].Claims = map[string][]string{"sub": {"*"}} },
		"audience claim":    func(s *ControlAPISpec) { s.OIDC[0].Claims = map[string][]string{"aud": {"x"}} },
		"http issuer":       func(s *ControlAPISpec) { s.OIDC[0].Issuer = "http://issuer.example" },
		"no audience":       func(s *ControlAPISpec) { s.OIDC[0].Audience = "" },
		"unknown role":      func(s *ControlAPISpec) { s.OIDC[0].Role = "owner" },
		"bad jwks":          func(s *ControlAPISpec) { s.OIDC[0].JWKSURL = "ftp://keys" },
		"short fingerprint": func(s *ControlAPISpec) { s.ClientCertificates[0].Fingerprint = "abc" },
		"duplicate name":    func(s *ControlAPISpec) { s.ClientCertificates[0].Name = "r" },
		"privileged port":   func(s *ControlAPISpec) { s.Port = 443 },
	} {
		spec := valid()
		mutate(&spec)
		if err := spec.normalize(); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

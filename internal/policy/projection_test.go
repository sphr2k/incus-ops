package policy

import (
	"slices"
	"testing"
)

func TestProjectionSelectsOnlyNeededJSON(t *testing.T) {
	p := Projection{
		Template: `{{ .auth.username }}:{{ .auth.password }}`,
		Extract:  map[string]string{"auth": "ACCESS", "unused": "UNUSED"},
	}
	plan, err := p.Plan()
	if err != nil || !slices.Equal(plan.Keys, []string{"ACCESS"}) {
		t.Fatalf("unexpected template fetch plan: %v, %v", plan.Keys, err)
	}
	output, err := plan.Render(map[string]string{
		"ACCESS": `{"username":"fixture","password":"one","extra":"ignored"}`,
		"UNUSED": "plaintext selected by a sibling output",
	})
	if err != nil || output != "fixture:one" {
		t.Fatalf("template selection failed: %v", err)
	}
	if _, err := plan.Render(map[string]string{"ACCESS": `{"username":"fixture"}`}); err == nil {
		t.Fatal("render accepted a missing field")
	}
	for _, unsafe := range []string{`{{ .auth }}`, `{{ range .auth }}{{ . }}{{ end }}`, `{{ .auth.username | printf "%s" }}`} {
		p.Template = unsafe
		if _, err := p.Plan(); err == nil {
			t.Fatal("accepted an expression beyond a selected JSON field")
		}
	}
}

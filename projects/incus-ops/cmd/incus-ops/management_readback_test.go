package main

import (
	"testing"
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

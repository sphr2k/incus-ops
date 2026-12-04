package main

import "testing"

func TestValidateGitCommand(t *testing.T) {
	checkRun(t, []string{"reconcile", "validate-git"}, 2, "expected -url and -ref")
	checkRun(t, []string{"reconcile", "validate-git", "-url", "file:///repo", "-ref", "refs/heads/main"}, 1, "requires an HTTPS repository URL")
}

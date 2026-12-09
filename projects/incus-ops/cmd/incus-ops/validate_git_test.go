package main

import "testing"

func TestValidateGitCommand(t *testing.T) {
	checkRun(t, []string{"validate", "--git-url", "https://git.example/repo.git"}, 2, "requires both --git-url and --ref")
	checkRun(t, []string{"validate", "--git-url", "file:///repo", "--ref", "refs/heads/main"}, 2, "requires an HTTPS repository URL")
}

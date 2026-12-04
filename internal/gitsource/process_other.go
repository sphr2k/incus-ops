//go:build !unix

package gitsource

import "os/exec"

func cancelProcessGroup(_ *exec.Cmd) {}

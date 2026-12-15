//go:build !linux && !darwin

package initwrap

import "os/exec"

func configurePreStartCmd(*exec.Cmd) {}

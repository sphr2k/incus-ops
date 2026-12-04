//go:build linux || darwin

package initwrap

import "syscall"

func replaceProcess(program string, argv, env []string) error {
	// Exec failures may contain runtime configuration. Return only the
	// public error category, including on an unsupported binary format.
	_ = syscall.Exec(program, argv, env)
	return ErrExec
}

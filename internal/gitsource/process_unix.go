//go:build unix

package gitsource

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// A fetch may spawn a transport and helpers. Stop them with the parent so they
// do not keep writing to the private repository after a canceled poll.
func cancelProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

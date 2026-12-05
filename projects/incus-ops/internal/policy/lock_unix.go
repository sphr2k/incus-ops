//go:build linux || darwin

package policy

import (
	"os"

	"golang.org/x/sys/unix"
)

// LockWriter holds the only writer lease for a volume until the file closes.
func LockWriter(root *os.Root) (*os.File, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

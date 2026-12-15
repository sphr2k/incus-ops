//go:build linux

package initwrap

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func privateTmpfs(root *os.Root, expected os.FileInfo) bool {
	dir, err := root.Open(".")
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat()
	if err != nil || !os.SameFile(info, expected) {
		return false
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uint32(os.Geteuid()) {
		return false
	}
	var fs unix.Statfs_t
	return unix.Fstatfs(int(dir.Fd()), &fs) == nil && fs.Type == unix.TMPFS_MAGIC
}

func isTmpfsMount(root *os.Root, expected os.FileInfo) bool {
	dir, err := root.Open(".")
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat()
	if err != nil || !os.SameFile(info, expected) {
		return false
	}
	var fs unix.Statfs_t
	return unix.Fstatfs(int(dir.Fd()), &fs) == nil && fs.Type == unix.TMPFS_MAGIC
}

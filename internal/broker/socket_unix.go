//go:build linux || darwin

package broker

import (
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type socketListener struct {
	dir        *os.Root
	inode      os.FileInfo
	server     *http.Server
	binding    *Binding
	done       chan struct{}
	generation uint64
}

func ownedDirectory(info os.FileInfo, disallowed os.FileMode) bool {
	return info.IsDir() && info.Mode().Perm()&disallowed == 0 && owned(info)
}

func owned(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

func lockDirectory(root *os.Root) (*os.File, error) {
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

func (s *service) listen(record policy.Binding, generation uint64) (_ *socketListener, listenErr error) {
	if err := s.socketDir.Mkdir(record.ID, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := s.socketDir.Lstat(record.ID)
	if err != nil || !ownedDirectory(info, 0o027) {
		return nil, errListeners
	}
	dir, err := s.socketDir.OpenRoot(record.ID)
	if err != nil {
		return nil, err
	}
	defer func() {
		if listenErr != nil {
			_ = dir.Close()
		}
	}()
	bindDir := filepath.Join(s.socketDir.Name(), record.ID)
	if !sameDirectory(dir, info, bindDir) {
		return nil, errListeners
	}
	if info.Mode().Perm() != 0o750 {
		directory, err := dir.Open(".")
		if err != nil {
			return nil, err
		}
		// The initial mkdir obeys the process umask. Apply the intended
		// shared-group traversal mode through the verified directory FD.
		if err := errors.Join(directory.Chmod(0o750), directory.Close()); err != nil {
			return nil, err
		}
	}
	if err := removeStaleSocket(dir); err != nil {
		return nil, err
	}
	binding, err := s.resolver.Bind(record.ID, generation, record.Env)
	if err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(bindDir, policy.SocketFile), Net: "unix"})
	if err != nil {
		binding.Revoke()
		return nil, err
	}
	// Unlink through the anchored directory and only if the inode is unchanged.
	listener.SetUnlinkOnClose(false)
	inode, err := dir.Lstat(policy.SocketFile)
	if err != nil || inode.Mode()&os.ModeSocket == 0 || !owned(inode) || !sameDirectory(dir, info, bindDir) {
		_ = listener.Close()
		binding.Revoke()
		return nil, errListeners
	}
	if err := dir.Chmod(policy.SocketFile, 0o660); err != nil {
		_ = listener.Close()
		binding.Revoke()
		_ = unlinkSocket(dir, inode)
		return nil, err
	}
	var connections atomic.Int32
	server := &http.Server{
		Handler:           binding,
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       4 * time.Second,
		WriteTimeout:      15 * time.Second,
		MaxHeaderBytes:    4096,
		ErrorLog:          log.New(io.Discard, "", 0),
		ConnState: func(conn net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				if connections.Add(1) > maxBindingRequests {
					_ = conn.Close()
				}
			case http.StateClosed, http.StateHijacked:
				connections.Add(-1)
			}
		},
	}
	live := &socketListener{dir: dir, inode: inode, server: server, binding: binding, done: make(chan struct{}), generation: generation}
	go func() {
		defer close(live.done)
		_ = server.Serve(listener)
		_ = listener.Close()
	}()
	return live, nil
}

func sameDirectory(root *os.Root, expected os.FileInfo, path string) bool {
	current, err := root.Stat(".")
	onDisk, diskErr := os.Lstat(path)
	return err == nil && diskErr == nil && os.SameFile(expected, current) && os.SameFile(expected, onDisk)
}

func removeStaleSocket(dir *os.Root) error {
	old, err := dir.Lstat(policy.SocketFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || old.Mode()&os.ModeSocket == 0 || !owned(old) {
		return errListeners
	}
	return unlinkSocket(dir, old)
}

func unlinkSocket(dir *os.Root, expected os.FileInfo) error {
	actual, err := dir.Lstat(policy.SocketFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !os.SameFile(expected, actual) {
		return errListeners
	}
	return dir.Remove(policy.SocketFile)
}

func (live *socketListener) running() bool {
	select {
	case <-live.done:
		return false
	default:
	}
	directory, err := live.dir.Stat(".")
	if err != nil || directory.Mode().Perm() != 0o750 {
		return false
	}
	info, err := live.dir.Lstat(policy.SocketFile)
	if err != nil || !os.SameFile(live.inode, info) || info.Mode().Perm() != 0o660 {
		return false
	}
	public, err := os.Lstat(filepath.Join(live.dir.Name(), policy.SocketFile))
	return err == nil && os.SameFile(info, public)
}

func (live *socketListener) stop() error {
	err := live.server.Close()
	live.binding.Revoke()
	<-live.done
	return errors.Join(err, unlinkSocket(live.dir, live.inode), live.dir.Close())
}

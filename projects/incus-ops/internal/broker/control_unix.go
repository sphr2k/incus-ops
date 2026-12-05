//go:build linux || darwin

package broker

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// The management socket is a separate capability, never a sibling of a
// workload listener. The directory is broker-owned and single-writer.
func (s *service) openControl(path string, cfg ServiceConfig) (*os.Root, error) {
	if !filepath.IsAbs(path) {
		return nil, errVolumes
	}
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, errVolumes
	}
	for _, other := range []string{cfg.PolicyDir, cfg.AckDir, cfg.StateDir, cfg.SocketDir, cfg.CredentialsDir, cfg.ImportPolicyDir} {
		if other == "" {
			continue
		}
		other, err := filepath.EvalSymlinks(other)
		if err != nil || pathsOverlap(path, other) {
			return nil, errVolumes
		}
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, errVolumes
	}
	fail := func() (*os.Root, error) { _ = root.Close(); return nil, errVolumes }
	info, err := root.Stat(".")
	if err != nil || !ownedDirectory(info, 0o027) || !sameDirectory(root, info, path) {
		return fail()
	}
	for _, other := range []*os.Root{s.policyDir, s.ackDir, s.stateDir, s.socketDir} {
		if other == nil {
			continue
		}
		otherInfo, err := other.Stat(".")
		if err != nil || os.SameFile(info, otherInfo) {
			return fail()
		}
	}
	lock, err := policy.LockWriter(root)
	if err != nil {
		return fail()
	}
	s.locks = append(s.locks, lock)
	return root, nil
}

func (s *service) startControl(ctx context.Context, cfg ServiceConfig, hub *brokercontrol.StatusHub) (func(), error) {
	root := s.controlRoot
	if root == nil {
		var err error
		root, err = s.openControl(cfg.ControlDir, cfg)
		if err != nil {
			return nil, err
		}
	} else {
		s.controlRoot = nil
	}
	name := brokercontrol.SocketName
	path := filepath.Join(root.Name(), name)
	info, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, errVolumes
	}
	old, err := root.Lstat(name)
	if err == nil {
		if old.Mode()&os.ModeSocket == 0 || !owned(old) {
			_ = root.Close()
			return nil, errVolumes
		}
		if err := root.Remove(name); err != nil {
			_ = root.Close()
			return nil, errVolumes
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		_ = root.Close()
		return nil, errVolumes
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		_ = root.Close()
		return nil, errVolumes
	}
	l.SetUnlinkOnClose(false)
	inode, err := root.Lstat(name)
	remove := func() {
		actual, err := root.Lstat(name)
		if err == nil && inode != nil && os.SameFile(inode, actual) {
			_ = root.Remove(name)
		}
	}
	if err != nil || inode.Mode()&os.ModeSocket == 0 || !owned(inode) || !sameDirectory(root, info, root.Name()) || root.Chmod(name, 0o660) != nil {
		_ = l.Close()
		remove()
		_ = root.Close()
		return nil, errVolumes
	}
	// DNS credential delivery retains its own socket and protocol.
	if s.rpcOnly {
		if err := s.startDNSListener(root); err != nil {
			_ = l.Close()
			remove()
			_ = root.Close()
			return nil, err
		}
	}
	var connections atomic.Int32
	server := &http.Server{
		Handler: brokercontrol.Handler(&rpcControl{StatusHub: hub, s: s}), ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 4 * time.Second,
		// Finite stream lifetime also bounds blocked writes by slow clients.
		WriteTimeout: 30 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 4096,
		ErrorLog:    log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context { return ctx },
		ConnState: func(conn net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				if connections.Add(1) > 16 {
					_ = conn.Close()
				}
			case http.StateClosed, http.StateHijacked:
				connections.Add(-1)
			}
		},
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(l) }()
	return func() {
		_ = server.Close()
		<-done
		remove()
		_ = root.Close()
	}, nil
}

// Publish a live observation of the exclusive RPC control plane.
func (s *service) publishControl(hub *brokercontrol.StatusHub, reloadErr error) {
	if hub == nil {
		return
	}
	s.lastReloadErr = reloadErr
	var ack policy.Ack
	var report policy.RefreshReport
	var armed map[string]uuid.UUID
	if reloadErr == nil {
		ack, report, armed = s.rpcStatus()
	}
	hub.Publish(s.session, s.current.Revision, ack, report, armed, time.Now())
}

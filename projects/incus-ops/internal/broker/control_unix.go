//go:build linux || darwin

package broker

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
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
	for _, other := range []string{cfg.StateDir, cfg.SocketDir, cfg.CredentialsDir} {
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
	for _, other := range []*os.Root{s.stateDir, s.socketDir} {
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

func (s *service) checkTCPCredentialIsolation(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	socketDir, err := filepath.EvalSymlinks(s.socketDir.Name())
	if err != nil {
		return errVolumes
	}
	for _, raw := range paths {
		if raw == "" {
			continue
		}
		if !filepath.IsAbs(raw) {
			return errVolumes
		}
		resolved, err := filepath.EvalSymlinks(raw)
		if err != nil {
			return errVolumes
		}
		if pathsOverlap(socketDir, resolved) || pathsOverlap(socketDir, filepath.Dir(resolved)) {
			return errors.New("broker TCP control credentials cannot overlap workload socket directory")
		}
	}
	return nil
}

// controlListenRetry is the pause between attempts to bind the TCP control
// address.
const controlListenRetry = 2 * time.Second

// listenControl binds the TCP control address and retries until it can. A
// member broker starts before its network assigns the address, for example
// while OVN is still converging after a host restart; exiting would leave the
// broker stopped until the reconciler starts it again.
func listenControl(ctx context.Context, address, iface string, retry time.Duration) (net.Listener, error) {
	for {
		bind := address
		var err error
		if iface != "" {
			bind, err = privateInterfaceAddress(iface)
		}
		if err == nil {
			var listener net.Listener
			listener, err = (&net.ListenConfig{}).Listen(ctx, "tcp", bind)
			if err == nil {
				return listener, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(retry):
		}
	}
}

func privateInterfaceAddress(name string) (string, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return "", err
	}
	addresses, err := iface.Addrs()
	if err != nil {
		return "", err
	}
	ips := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		if prefix, err := netip.ParsePrefix(address.String()); err == nil {
			ips = append(ips, prefix.Addr())
		}
	}
	ip, err := brokercontrol.PrivateControlIP(ips)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(ip.String(), brokercontrol.PrivatePort), nil
}

func (s *service) startControl(ctx context.Context, hub *brokercontrol.StatusHub, tcp *TCPControlConfig) (func(), error) {
	if tcp != nil {
		if tcp.Interface == "" {
			host, port, err := net.SplitHostPort(tcp.Address)
			if err != nil || net.ParseIP(host) == nil || net.ParseIP(host).IsUnspecified() || port == "" {
				return nil, errors.New("broker TCP control requires an explicit bind IP and port")
			}
		} else if tcp.Address != "" {
			return nil, errors.New("broker TCP control requires either a bind address or a management interface")
		}
		if err := s.checkTCPCredentialIsolation(tcp.CredentialPaths); err != nil {
			return nil, err
		}
		cfg, trust, scope, err := tcp.tlsConfig()
		if err != nil {
			return nil, err
		}
		if !scope.Valid() || hub.Scope() != scope {
			return nil, errors.New("broker TCP control requires a matching deployment and member scope")
		}
		listener, err := listenControl(ctx, tcp.Address, tcp.Interface, controlListenRetry)
		if err != nil {
			return nil, errors.New("cannot listen on broker TCP control address")
		}
		return s.serveControl(ctx, brokercontrol.TCPHandlerWithTrust(&rpcControl{StatusHub: hub, s: s}, trust), tls.NewListener(listener, cfg), func() {}), nil
	}

	root := s.controlRoot
	name := brokercontrol.SocketName
	path := filepath.Join(root.Name(), name)
	info, err := root.Stat(".")
	if err != nil {
		return nil, errVolumes
	}
	old, err := root.Lstat(name)
	if err == nil {
		if old.Mode()&os.ModeSocket == 0 || !owned(old) {
			return nil, errVolumes
		}
		if err := root.Remove(name); err != nil {
			return nil, errVolumes
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errVolumes
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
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
		return nil, errVolumes
	}
	return s.serveControl(ctx, brokercontrol.Handler(&rpcControl{StatusHub: hub, s: s}), l, remove), nil
}

func (s *service) serveControl(ctx context.Context, handler http.Handler, l net.Listener, remove func()) func() {
	var connections atomic.Int32
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 4 * time.Second,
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
	}
}

// Publish a live observation of the exclusive RPC control plane.
func (s *service) publishControl(hub *brokercontrol.StatusHub, reloadErr error) {
	s.lastReloadErr = reloadErr
	var ack policy.Ack
	var report policy.RefreshReport
	var armed map[string]uuid.UUID
	var material map[string]brokercontrol.MaterialReadiness
	if reloadErr == nil {
		ack, report, armed, material = s.rpcStatus()
	}
	hub.PublishWithMaterial(s.session, s.current.Revision, ack, report, armed, material, time.Now())
}

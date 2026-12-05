//go:build linux || darwin

package broker

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// A rule authorizes exactly the selected provider projections for a repository.
// Scope is independent of the pinned digest, so rotations within scope require
// no update to the operator allowlist.
type registryRule struct {
	Project    string `json:"project"`
	Registry   string `json:"registry"`
	Repository string `json:"repository"`
	Username   string `json:"usernameSelector"`
	Password   string `json:"passwordSelector"`
}

func (s *service) authorizeRegistry(request policy.RegistryRequest, rules []registryRule) (policy.RegistryGrant, bool) {
	snapshot, err := policy.ReadBundle(s.policyDir)
	if err != nil || snapshot.Revision != request.Revision {
		return policy.RegistryGrant{}, false
	}
	ack, err := policy.ReadAck(s.ackDir)
	if err != nil || !ack.Current(request.Revision, time.Now(), 2*ackHeartbeat) {
		return policy.RegistryGrant{}, false
	}
	for _, grant := range snapshot.Bundle.Registries {
		if grant.Target != request.Target {
			continue
		}
		rule := registryRule{grant.Target.Project, grant.Target.Registry, grant.Target.Repository,
			grant.Username.Selector(), grant.Password.Selector()}
		return grant, slices.Contains(rules, rule)
	}
	return policy.RegistryGrant{}, false
}

func (s *service) startRegistryListener(cfg ServiceConfig) (func(), error) {
	if !filepath.IsAbs(cfg.RegistrySocketDir) || !filepath.IsAbs(cfg.RegistryAllowlist) {
		return nil, errVolumes
	}
	path, err := filepath.EvalSymlinks(cfg.RegistrySocketDir)
	if err != nil {
		return nil, errVolumes
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, errVolumes
	}
	defer func() { _ = root.Close() }()
	info, err := root.Stat(".")
	if err != nil || !ownedDirectory(info, 0o077) {
		return nil, errVolumes
	}
	for _, other := range []*os.Root{s.policyDir, s.ackDir, s.stateDir, s.socketDir} {
		dir, err := filepath.EvalSymlinks(other.Name())
		otherInfo, statErr := other.Stat(".")
		if err != nil || statErr != nil || pathsOverlap(dir, path) || os.SameFile(info, otherInfo) {
			return nil, errVolumes
		}
	}
	allow, err := os.OpenRoot(filepath.Dir(cfg.RegistryAllowlist))
	if err != nil {
		return nil, errVolumes
	}
	defer func() { _ = allow.Close() }()
	raw, err := policy.ReadFile(allow, filepath.Base(cfg.RegistryAllowlist), 256<<10)
	var rules []registryRule
	if err != nil || policy.DecodeStrict(raw, &rules) != nil || len(rules) == 0 {
		return nil, errPolicy
	}
	lock, err := policy.LockWriter(root)
	if err != nil {
		return nil, errVolumes
	}
	socket := filepath.Join(path, policy.RegistrySocket)
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = lock.Close()
		return nil, errListeners
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		_ = lock.Close()
		return nil, errListeners
	}
	if err := os.Chmod(socket, 0600); err != nil {
		_ = listener.Close()
		_ = lock.Close()
		return nil, errListeners
	}
	server := &http.Server{ReadHeaderTimeout: bodyReadTimeout, ReadTimeout: bodyReadTimeout, WriteTimeout: resolveTimeout + bodyReadTimeout,
		Handler: s.resolver.RegistryHandler(func(request policy.RegistryRequest) (policy.RegistryGrant, bool) {
			return s.authorizeRegistry(request, rules)
		})}
	go func() { _ = server.Serve(listener) }()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), resolveTimeout+bodyReadTimeout)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = listener.Close()
		_ = lock.Close()
	}, nil
}

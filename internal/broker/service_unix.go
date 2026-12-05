//go:build linux || darwin

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/bootstrap"
	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	stateFile    = "high-water.json"
	maxStateSize = 32 << 20
)

var (
	errVolumes   = errors.New("broker requires distinct trusted volume directories")
	errHighWater = errors.New("broker high-water state unavailable")
	errPolicy    = errors.New("broker policy unavailable")
	errListeners = errors.New("broker listeners unavailable")
	errAck       = errors.New("broker acknowledgment unavailable")
)

type highWater struct {
	Version int `json:"version"`
	policy.Revision
	Bindings  map[string]string `json:"bindings"`
	Retired   map[string]bool   `json:"retired"`
	Transport string            `json:"transport,omitempty"`
	Policy    []byte            `json:"policy,omitempty"`
}

type service struct {
	policyDir, ackDir, stateDir, socketDir *os.Root
	locks                                  []*os.File
	current                                highWater
	resolver                               *Resolver
	listeners                              map[string]*socketListener
	session                                uuid.UUID
	dnsServer                              *http.Server
	dnsDone                                chan struct{}
	mu                                     sync.Mutex
	rpcOnly                                bool
	fenced                                 bool
	fatal                                  error
	lastReloadErr                          error
	controlRoot                            *os.Root
}

func run(ctx context.Context, cfg ServiceConfig, provider Provider, status func(string)) error {
	service, err := openService(cfg, provider)
	if err != nil {
		return err
	}
	defer service.close()
	if cfg.RegistrySocketDir != "" {
		stop, err := service.startRegistryListener(cfg)
		if err != nil {
			return err
		}
		defer stop()
	}
	if cfg.BootstrapIdentity != "" {
		if !policy.ValidDigest(cfg.BootstrapIdentity) || !service.bootstrapReady(ctx, cfg.BootstrapIdentity) {
			return errors.New("broker could not verify its bootstrap provider credentials and readiness")
		}
	}

	var hub *brokercontrol.StatusHub
	if cfg.ControlDir != "" {
		hub = brokercontrol.NewStatusHub(service.session)
		closeControl, err := service.startControl(ctx, cfg, hub)
		if err != nil {
			return err
		}
		defer closeControl()
	}

	ticker := time.NewTicker(policyPoll)
	defer ticker.Stop()
	var previous string
	for ctx.Err() == nil {
		service.mu.Lock()
		var err error
		if service.rpcOnly {
			err = service.reloadRPC()
		} else {
			err = service.reload()
		}
		service.publishControl(hub, err)
		service.mu.Unlock()
		if errors.Is(err, errHighWater) {
			return errHighWater
		}
		next := "ready"
		if err != nil {
			next = err.Error()
		}
		if next != previous && status != nil {
			status(next)
		}
		previous = next
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return nil
}

func openService(cfg ServiceConfig, provider Provider) (_ *service, openErr error) {
	if (cfg.RegistrySocketDir == "") != (cfg.RegistryAllowlist == "") {
		return nil, errVolumes
	}
	if cfg.Epoch == uuid.Nil || (provider == nil && cfg.CredentialsDir == "") {
		return nil, errHighWater
	}
	s := &service{resolver: NewResolver(provider), listeners: make(map[string]*socketListener), session: uuid.New(), rpcOnly: cfg.ControlDir != ""}
	s.resolver.metrics = cfg.Metrics
	if cfg.CredentialsDir != "" {
		if !filepath.IsAbs(cfg.CredentialsDir) {
			return nil, errVolumes
		}
		s.resolver.credentialsDir = cfg.CredentialsDir
	}
	defer func() {
		if openErr != nil {
			s.closeFiles()
		}
	}()
	if (s.rpcOnly && (cfg.PolicyDir != "" || cfg.AckDir != "")) || (!s.rpcOnly && (cfg.PolicyDir == "" || cfg.AckDir == "" || cfg.ImportPolicyDir != "")) {
		return nil, errVolumes
	}
	names := []string{cfg.StateDir, cfg.SocketDir}
	roots := []**os.Root{&s.stateDir, &s.socketDir}
	if !s.rpcOnly {
		names = append(names, cfg.PolicyDir, cfg.AckDir)
		roots = append(roots, &s.policyDir, &s.ackDir)
	}
	infos := make([]os.FileInfo, 0, len(names))
	for i, path := range names {
		if !filepath.IsAbs(path) {
			return nil, errVolumes
		}
		path, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, errVolumes
		}
		for _, other := range names[:i] {
			if pathsOverlap(path, other) {
				return nil, errVolumes
			}
		}
		names[i] = path
		root, err := os.OpenRoot(path)
		if err != nil {
			return nil, errVolumes
		}
		*roots[i] = root
		info, err := root.Stat(".")
		if err != nil {
			return nil, errVolumes
		}
		for _, other := range infos {
			if os.SameFile(info, other) {
				return nil, errVolumes
			}
		}
		infos = append(infos, info)
	}
	if !ownedDirectory(infos[0], 0o077) || !ownedDirectory(infos[1], 0o022) || (!s.rpcOnly && !ownedDirectory(infos[3], 0o022)) {
		return nil, errVolumes
	}
	for _, root := range []*os.Root{s.ackDir, s.stateDir, s.socketDir} {
		if root == nil {
			continue
		}
		lock, err := policy.LockWriter(root)
		if err != nil {
			return nil, errVolumes
		}
		s.locks = append(s.locks, lock)
	}
	if s.ackDir != nil && errors.Join(policy.RemoveFile(s.ackDir, policy.AckFile), policy.RemoveFile(s.ackDir, policy.RefreshFile)) != nil {
		return nil, errAck
	}
	if s.rpcOnly {
		var err error
		s.controlRoot, err = s.openControl(cfg.ControlDir, cfg)
		if err != nil {
			return nil, err
		}
	}
	if err := s.openState(cfg); err != nil {
		return nil, errHighWater
	}
	return s, nil
}

func (s *service) bootstrapReady(ctx context.Context, identity string) bool {
	marker := identity + "\n"
	raw, err := policy.ReadFile(s.stateDir, bootstrap.ReadyFile, 128)
	if !errors.Is(err, os.ErrNotExist) {
		return err == nil && string(raw) == marker
	}
	raw, err = policy.ReadFile(s.stateDir, bootstrap.ProvidersFile, 64<<10)
	var providers []policy.DopplerSource
	if err != nil || policy.DecodeStrict(raw, &providers) != nil || len(providers) == 0 || len(providers) > 64 {
		return false
	}
	for i := range providers {
		source := policy.ProviderSource{Doppler: &providers[i]}
		const configKey = "DOPPLER_CONFIG"
		const projectKey = "DOPPLER_PROJECT"
		projection := policy.Projection{Source: source, Key: configKey}
		if _, err := projection.Plan(); err != nil {
			return false
		}
		values, err := s.resolver.readSource(ctx, source, []string{configKey, projectKey})
		if err != nil || values[configKey] != providers[i].Config || values[projectKey] != providers[i].Project {
			return false
		}
	}
	return policy.WriteFile(s.stateDir, bootstrap.ReadyFile, []byte(marker), 0600) == nil
}

func pathsOverlap(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	separator := string(os.PathSeparator)
	return a == b || strings.HasPrefix(a+separator, strings.TrimRight(b, separator)+separator) ||
		strings.HasPrefix(b+separator, strings.TrimRight(a, separator)+separator)
}

func (s *service) close() {
	if s.dnsServer != nil {
		_ = s.dnsServer.Close()
		<-s.dnsDone
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.stopAll()
	if s.ackDir != nil {
		_ = policy.RemoveFile(s.ackDir, policy.AckFile)
		_ = policy.RemoveFile(s.ackDir, policy.RefreshFile)
	}
	s.closeFiles()
}

func (s *service) closeFiles() {
	for _, file := range s.locks {
		_ = file.Close()
	}
	for _, root := range []*os.Root{s.policyDir, s.ackDir, s.stateDir, s.socketDir, s.controlRoot} {
		if root != nil {
			_ = root.Close()
		}
	}
}

func (s *service) openState(cfg ServiceConfig) error {
	raw, err := policy.ReadFile(s.stateDir, stateFile, maxStateSize)
	if cfg.InitializeState && (cfg.BootstrapIdentity == "" || errors.Is(err, os.ErrNotExist)) {
		// An explicit bootstrap cannot reset a previous epoch or reuse a socket volume.
		_, readyErr := s.stateDir.Lstat(bootstrap.ReadyFile)
		if !errors.Is(err, os.ErrNotExist) || !errors.Is(readyErr, os.ErrNotExist) || !emptyDirectory(s.socketDir) {
			return errHighWater
		}
		s.current = highWater{
			Version: policy.Version, Revision: policy.Revision{Epoch: cfg.Epoch},
			Bindings: make(map[string]string), Retired: make(map[string]bool),
		}
		if s.rpcOnly {
			s.current.Transport = "rpc"
		}
		return s.saveState(s.current)
	}
	if err != nil || policy.DecodeStrict(raw, &s.current) != nil || !s.current.valid(cfg.Epoch) {
		return errHighWater
	}
	if !s.rpcOnly {
		if s.current.Transport != "" {
			return errHighWater
		}
		return nil
	}
	if s.current.Transport == "rpc" {
		return nil
	}
	// A legacy state is imported only explicitly, against the exact
	// accepted revision. No reset or recovery from a stale policy file.
	if cfg.ImportPolicyDir == "" || !filepath.IsAbs(cfg.ImportPolicyDir) {
		return errHighWater
	}
	importPath, err := filepath.EvalSymlinks(cfg.ImportPolicyDir)
	if err != nil {
		return errHighWater
	}
	for _, other := range []*os.Root{s.stateDir, s.socketDir, s.controlRoot} {
		if other != nil && pathsOverlap(importPath, other.Name()) {
			return errHighWater
		}
	}
	dir, err := os.OpenRoot(importPath)
	if err != nil {
		return errHighWater
	}
	defer func() { _ = dir.Close() }()
	if s.current.Generation != 0 {
		raw, err := policy.ReadFile(dir, policy.BundleFile, policy.MaxBundleSize)
		snapshot, decodeErr := policy.DecodeBundle(raw)
		if err != nil || decodeErr != nil || snapshot.Revision != s.current.Revision {
			return errHighWater
		}
		if _, err := s.next(snapshot); err != nil {
			return errHighWater
		}
		s.current.Policy = raw
	}
	s.current.Transport = "rpc"
	return s.saveState(s.current)
}

func emptyDirectory(root *os.Root) bool {
	directory, err := root.Open(".")
	if err != nil {
		return false
	}
	defer func() { _ = directory.Close() }()
	names, err := directory.Readdirnames(1)
	return len(names) == 0 && errors.Is(err, io.EOF)
}

func (state highWater) valid(epoch uuid.UUID) bool {
	if state.Version != policy.Version || state.Epoch != epoch || state.Bindings == nil || state.Retired == nil || (state.Transport != "" && state.Transport != "rpc") || (state.Transport == "" && len(state.Policy) != 0) {
		return false
	}
	if state.Generation == 0 {
		return state.Hash == "" && len(state.Bindings) == 0 && len(state.Retired) == 0 && len(state.Policy) == 0
	}
	if !state.Valid() {
		return false
	}
	if state.Transport == "rpc" {
		snapshot, err := policy.DecodeBundle(state.Policy)
		if err != nil || snapshot.Revision != state.Revision || len(snapshot.Bundle.Bindings) != len(state.Bindings) {
			return false
		}
		for _, grant := range snapshot.Bundle.Bindings {
			if state.Bindings[grant.ID] != grant.Fingerprint() {
				return false
			}
		}
	}
	for id, fingerprint := range state.Bindings {
		if !policy.ValidBindingID(id) || !policy.ValidDigest(fingerprint) || state.Retired[id] {
			return false
		}
	}
	for id, retired := range state.Retired {
		if !retired || !policy.ValidBindingID(id) {
			return false
		}
	}
	return true
}

func (s *service) saveState(next highWater) error {
	raw, err := json.Marshal(next)
	if err != nil || len(raw) > maxStateSize {
		return errHighWater
	}
	return policy.WriteFile(s.stateDir, stateFile, raw, 0o600)
}

func (s *service) next(snapshot policy.Snapshot) (highWater, error) {
	current := s.current
	if snapshot.Revision.Epoch != current.Epoch || snapshot.Revision.Generation < current.Generation ||
		snapshot.Revision.Generation == current.Generation && snapshot.Revision.Hash != current.Hash {
		return highWater{}, errPolicy
	}
	if snapshot.Revision == current.Revision {
		if len(snapshot.Bundle.Bindings) != len(current.Bindings) {
			return highWater{}, errHighWater
		}
		for _, binding := range snapshot.Bundle.Bindings {
			if current.Bindings[binding.ID] != binding.Fingerprint() {
				return highWater{}, errHighWater
			}
		}
		return current, nil
	}
	next := highWater{Version: policy.Version, Revision: snapshot.Revision, Transport: current.Transport, Bindings: make(map[string]string), Retired: make(map[string]bool)}
	for _, binding := range snapshot.Bundle.Bindings {
		if _, err := bindingKeys(binding.Env, binding.Files); err != nil {
			return highWater{}, errPolicy
		}
		fingerprint := binding.Fingerprint()
		if prior := current.Bindings[binding.ID]; current.Retired[binding.ID] || prior != "" && prior != fingerprint {
			return highWater{}, errPolicy
		}
		next.Bindings[binding.ID] = fingerprint
	}
	for id := range current.Retired {
		next.Retired[id] = true
	}
	for id := range current.Bindings {
		if _, exists := next.Bindings[id]; !exists {
			next.Retired[id] = true
		}
	}
	return next, nil
}

func (s *service) reload() error {
	snapshot, err := policy.ReadBundle(s.policyDir)
	if err != nil {
		return s.reject()
	}
	return s.applySnapshot(snapshot, nil)
}

func (s *service) applySnapshot(snapshot policy.Snapshot, data []byte) error {
	next, err := s.next(snapshot)
	if err != nil {
		_ = s.reject()
		return err
	}
	changed := s.current.Revision != next.Revision
	var stopErr error
	for id, live := range s.listeners {
		if _, active := next.Bindings[id]; active && live.running() {
			continue
		}
		delete(s.listeners, id)
		stopErr = errors.Join(stopErr, live.stop())
	}
	if changed {
		if s.rpcOnly {
			next.Policy = slices.Clone(data)
		}
		// Persist revocations before granting any new listener, including on restart.
		if err := s.saveState(next); err != nil {
			_ = s.stopAll()
			s.clearAck()
			return errHighWater
		}
		s.current = next
		s.resolver.snapshots.retain(snapshot.Bundle.Bindings)
	}
	if stopErr != nil {
		s.clearAck()
		return errListeners
	}
	for _, binding := range snapshot.Bundle.Bindings {
		live := s.listeners[binding.ID]
		if live == nil {
			live, err = s.listen(binding, next.Generation)
			if err != nil {
				s.clearAck()
				return errListeners
			}
			s.listeners[binding.ID] = live
		}
		live.binding.configureRefresh(binding.RefreshInterval, s.session, s.policyDir)
		if live.generation != next.Generation {
			live.binding.setGeneration(next.Generation)
			live.generation = next.Generation
		}
	}
	if s.rpcOnly {
		return nil
	}
	if err := s.publishRefresh(next.Revision); err != nil {
		s.clearAck()
		return err
	}
	if err := s.ack(next); err != nil {
		return err
	}
	if len(snapshot.Bundle.DNS) != 0 {
		_ = s.startDNSListener(s.ackDir)
	}
	return nil
}

func (s *service) reject() error {
	_ = s.stopAll()
	s.clearAck()
	if s.ackDir != nil {
		_ = policy.RemoveFile(s.ackDir, policy.RefreshFile)
	}
	return errPolicy
}

func (s *service) clearAck() {
	if s.ackDir != nil {
		_ = policy.RemoveFile(s.ackDir, policy.AckFile)
	}
}

func (s *service) stopAll() error {
	var err error
	for id, live := range s.listeners {
		err = errors.Join(err, live.stop())
		delete(s.listeners, id)
	}
	s.resolver.snapshots.retain(nil)
	return err
}

func (s *service) ack(next highWater) error {
	now := time.Now().UTC()
	ready := make([]string, 0, len(s.listeners))
	for id, listener := range s.listeners {
		if !listener.running() {
			_ = policy.RemoveFile(s.ackDir, policy.AckFile)
			return errListeners
		}
		ready = append(ready, id)
	}
	slices.Sort(ready)
	old, err := policy.ReadAck(s.ackDir)
	if err == nil && old.Version == policy.Version && old.Revision == next.Revision && slices.Equal(old.Ready, ready) &&
		!old.RefreshedAt.After(now) && now.Sub(old.RefreshedAt) < ackHeartbeat {
		return nil
	}
	data, err := json.Marshal(policy.Ack{Version: policy.Version, Revision: next.Revision, Ready: ready, RefreshedAt: now})
	if err != nil || len(data) > policy.MaxBundleSize || policy.WriteFile(s.ackDir, policy.AckFile, data, 0o644) != nil {
		return errAck
	}
	return nil
}

func (s *service) publishRefresh(revision policy.Revision) error {
	round := time.Now()
	results := make(map[string]policy.RefreshResult)
	for id, listener := range s.listeners {
		if result, enabled := listener.binding.refreshRound(round); enabled {
			results[id] = result
		}
	}
	if len(results) == 0 {
		return policy.RemoveFile(s.ackDir, policy.RefreshFile)
	}
	data, err := json.Marshal(policy.RefreshReport{Revision: revision, Session: s.session, RefreshedAt: round.UTC(), Results: results})
	if err != nil || len(data) > policy.MaxBundleSize || policy.WriteFile(s.ackDir, policy.RefreshFile, data, 0o644) != nil {
		return errAck
	}
	return nil
}

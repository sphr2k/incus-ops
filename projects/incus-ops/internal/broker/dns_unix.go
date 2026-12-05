//go:build linux || darwin

package broker

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func (s *service) startDNSListener(root *os.Root) error {
	if s.dnsServer != nil {
		return nil
	}
	if err := removeNamedSocket(root, policy.DNSCredentialSocket); err != nil {
		return err
	}
	address := filepath.Join(root.Name(), policy.DNSCredentialSocket)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: address, Net: "unix"})
	if err != nil {
		return err
	}
	if err := root.Chmod(policy.DNSCredentialSocket, 0o600); err != nil {
		_ = listener.Close()
		return err
	}
	server := &http.Server{
		Handler:           http.HandlerFunc(s.serveDNSCredential),
		ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 4 * time.Second,
		WriteTimeout: 15 * time.Second, MaxHeaderBytes: 4096,
	}
	s.dnsServer = server
	s.dnsDone = make(chan struct{})
	go func() {
		defer close(s.dnsDone)
		_ = server.Serve(listener)
		_ = listener.Close()
	}()
	return nil
}

func removeNamedSocket(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || info.Mode()&os.ModeSocket == 0 || !owned(info) {
		return errListeners
	}
	return root.Remove(name)
}

func (s *service) currentDNSGrant(request policy.DNSCredentialRequest) (policy.DNSGrant, bool) {
	var snapshot policy.Snapshot
	var err error
	if s.rpcOnly {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.fenced || s.fatal != nil || s.lastReloadErr != nil || s.current.Revision != request.Revision {
			return policy.DNSGrant{}, false
		}
		snapshot, err = policy.DecodeBundle(s.current.Policy)
	} else {
		ack, ackErr := policy.ReadAck(s.ackDir)
		if ackErr != nil || !ack.Current(request.Revision, time.Now(), 20*time.Second) {
			return policy.DNSGrant{}, false
		}
		snapshot, err = policy.ReadBundle(s.policyDir)
	}
	if err != nil || snapshot.Revision != request.Revision {
		return policy.DNSGrant{}, false
	}
	grant, ok := snapshot.Bundle.DNS[request.Provider]
	return grant, ok && grant.ZoneID == request.ZoneID
}

func (s *service) serveDNSCredential(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != policy.DNSCredentialPath {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2048))
	var request policy.DNSCredentialRequest
	if err != nil || policy.DecodeStrict(raw, &request) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	grant, valid := s.currentDNSGrant(request)
	if !valid {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	token, err := s.resolver.resolveDNSToken(ctx, grant)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if _, valid := s.currentDNSGrant(request); !valid {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = io.WriteString(w, token)
}

func (r *Resolver) resolveDNSToken(ctx context.Context, grant policy.DNSGrant) (string, error) {
	plan, err := grant.Token.Plan()
	if err != nil {
		return "", ErrProviderDenied
	}
	values, err := r.readSourceSince(ctx, grant.Token.Source, plan.Keys, time.Now())
	if err != nil {
		return "", err
	}
	token, err := plan.Render(values)
	token = strings.TrimSpace(token)
	if err != nil || len(token) == 0 || len(token) > policy.DNSCredentialMaxBytes ||
		strings.ContainsFunc(token, func(r rune) bool { return r < '!' || r > '~' }) {
		return "", ErrProviderResponse
	}
	return token, nil
}

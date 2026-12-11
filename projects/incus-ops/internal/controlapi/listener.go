package controlapi

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// Listener serves the control API for the currently accepted declaration. A
// failure here is reported and retried by the caller; it never affects
// reconciliation.
type Listener struct {
	service  *Service
	stateDir string
	audit    func(map[string]any)
	client   *http.Client
	host     string

	mu      sync.Mutex
	current string
	server  *http.Server
	stopped chan struct{}
}

// NewListener serves service with the server identity kept under stateDir.
// host is the bind address; empty binds every interface.
func NewListener(service *Service, stateDir, host string, audit func(map[string]any)) *Listener {
	if audit == nil {
		audit = func(map[string]any) {}
	}
	return &Listener{service: service, stateDir: stateDir, host: host, audit: audit,
		client: &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// Apply (re)starts the listener when the declaration changed and stops it
// when spec is nil.
func (l *Listener) Apply(spec *manifest.ControlAPISpec) error {
	key := ""
	if spec != nil {
		data, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		key = string(data)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if key == l.current && (key == "" || l.server != nil) {
		return nil
	}
	l.stopLocked()
	l.current = key
	if spec == nil {
		l.audit(map[string]any{"Kind": "control_api", "State": "Disabled"})
		return nil
	}
	if err := l.startLocked(*spec); err != nil {
		l.current = ""
		l.audit(map[string]any{"Kind": "control_api", "State": "Failed", "Reason": "listener_unavailable"})
		return err
	}
	return nil
}

func (l *Listener) startLocked(spec manifest.ControlAPISpec) error {
	auth, err := NewAuthenticator(spec, l.client)
	if err != nil {
		return err
	}
	identity, pin, err := LoadOrCreateIdentity(l.stateDir, time.Now())
	if err != nil {
		return err
	}
	address := net.JoinHostPort(l.host, strconv.Itoa(spec.ListenPort()))
	ln, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           NewHandler(l.service, auth, DeviceLogins(spec), l.audit),
		TLSConfig:         ServerTLSConfig(identity),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = server.ServeTLS(ln, "", "")
	}()
	l.server, l.stopped = server, stopped
	l.audit(map[string]any{"Kind": "control_api", "State": "Serving", "Port": spec.ListenPort(),
		"ServerPin": "sha256:" + pin, "OIDCRules": len(spec.OIDC), "ClientCertificates": len(spec.ClientCertificates)})
	return nil
}

func (l *Listener) stopLocked() {
	if l.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := l.server.Shutdown(ctx); err != nil {
		_ = l.server.Close()
	}
	cancel()
	<-l.stopped
	l.server, l.stopped = nil, nil
}

// Close stops the listener.
func (l *Listener) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopLocked()
	l.current = ""
}

// Pending reports whether the last Apply failed and should be retried.
func (l *Listener) Pending(spec *manifest.ControlAPISpec) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return spec != nil && l.server == nil
}

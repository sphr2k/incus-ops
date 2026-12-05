package telemetry

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"
)

// StartIncusSocket serves only project metrics. The caller must provision
// the parent directory as an exclusive, read-only mount for the scraper.
func StartIncusSocket(ctx context.Context, socket string, collect func(context.Context) ([]byte, error), log io.Writer) func() {
	return StartReadSocket(ctx, socket, "/metrics", "text/plain; version=0.0.4; charset=utf-8", collect, log)
}

// StartReadSocket serves one fixed read-only path from an isolated Unix socket.
func StartReadSocket(ctx context.Context, socket, path, contentType string, collect func(context.Context) ([]byte, error), log io.Writer) func() {
	listener, err := listenIncusSocket(ctx, socket)
	if err != nil {
		_, _ = io.WriteString(log, "Incus metrics socket unavailable\n")
		return func() {}
	}
	busy := make(chan struct{}, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI != path {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		select {
		case busy <- struct{}{}:
			defer func() { <-busy }()
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		data, err := collect(ctx)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(data)
	})
	return serve(ctx, listener, handler, 7*time.Second, log)
}

func listenIncusSocket(ctx context.Context, path string) (net.Listener, error) {
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode()&os.ModeSocket != 0:
		conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
		if err == nil {
			_ = conn.Close()
			return nil, errors.New("metrics socket is already listening")
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, errors.New("metrics socket path is unavailable")
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	// The socket is only visible inside the producer and consumer mounts.
	// Their OCI users need not share a UID or GID.
	if err := os.Chmod(path, 0666); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

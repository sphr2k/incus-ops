package telemetry

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
)

var errAddress = errors.New("metrics listen address must be a loopback or private IP with an explicit port")

func ValidateAddress(value string) error {
	if value == "" {
		return nil
	}
	address, err := netip.ParseAddrPort(value)
	if err != nil {
		return errAddress
	}
	ip := address.Addr().Unmap()
	if !ip.IsLoopback() && !ip.IsPrivate() {
		return errAddress
	}
	return nil
}

// Start serves the metrics handler until ctx is canceled. Collection and
// scrape failures never participate in the roles' main control paths.
func Start(ctx context.Context, address string, handler http.Handler, log io.Writer) func() {
	if err := ValidateAddress(address); err != nil || address == "" {
		return func() {}
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		_, _ = io.WriteString(log, "metrics listener unavailable\n")
		return func() {}
	}
	return serve(ctx, listener, handler, 4*time.Second, log)
}

func serve(ctx context.Context, listener net.Listener, handler http.Handler, timeout time.Duration, log io.Writer) func() {
	srv := &http.Server{
		Handler: handler, ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second,
		WriteTimeout: timeout, IdleTimeout: 8 * time.Second, MaxHeaderBytes: 8192,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_, _ = io.WriteString(log, "metrics listener stopped unexpectedly\n")
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	return func() {
		stop()
		_ = srv.Close()
		<-done
	}
}

//go:build linux || darwin

package broker

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestControlListenWaitsForItsAddress(t *testing.T) {
	// Hold the address so the first attempts fail, as before the network
	// assigns it, then release it.
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := held.Addr().String()
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = held.Close()
	}()
	listener, err := listenControl(t.Context(), address, "", 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	_ = listener.Close()

	blocked, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocked.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := listenControl(ctx, blocked.Addr().String(), "", 20*time.Millisecond); err == nil {
		t.Fatal("listened on an address held by another listener")
	}
}

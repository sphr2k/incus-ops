package engine

import (
	"net"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestInstanceHealthTracksObservedPower(t *testing.T) {
	h := healthController{owner: uuid.New()}
	n := node{key: manifest.Identity{Name: "service"}, instance: &manifest.Instance{
		Spec: manifest.InstanceSpec{Health: &manifest.InstanceHealth{Mode: "Instance"}},
	}}
	for _, test := range []struct {
		live map[string]api.Instance
		want string
	}{
		{nil, "Unknown"},
		{map[string]api.Instance{}, "Down"},
		{map[string]api.Instance{"service": {StatusCode: api.Stopped}}, "Down"},
		{map[string]api.Instance{"service": {StatusCode: api.Running}}, "Up"},
	} {
		if got := h.check(t.Context(), n, test.live); got.Status != test.want || got.Mode != "Instance" {
			t.Fatalf("health=%+v, want Instance/%s", got, test.want)
		}
	}
}

func TestTCPProbeDetectsListenerRecovery(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	address := listener.Addr().(*net.TCPAddr)
	if got := tcpHealth(t.Context(), address.IP.String(), uint16(address.Port)); got != "Up" {
		t.Fatal(got)
	}
	_ = listener.Close()
	if got := tcpHealth(t.Context(), address.IP.String(), uint16(address.Port)); got != "Down" {
		t.Fatal(got)
	}
}

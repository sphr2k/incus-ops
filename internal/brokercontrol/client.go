package brokercontrol

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1/controlpbconnect"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const SocketName = "control.sock"
const maxMessageBytes = policy.MaxBundleSize

type Client struct {
	http *http.Client
	wire controlpbconnect.BrokerControlClient
}

func NewClient(socketPath string) (*Client, error) {
	if !filepath.IsAbs(socketPath) {
		return nil, errors.New("absolute broker control socket required")
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second,
	}
	h := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	wire := connect.NewClient(connecthttp.NewTransport(h, "http://broker.local", connecthttp.WithReadMaxBytes(maxMessageBytes)))
	return &Client{http: h, wire: controlpbconnect.NewBrokerControlClient(wire)}, nil
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) GetStatus(ctx context.Context) (*pb.BrokerStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return c.wire.GetStatus(ctx, &pb.StatusRequest{})
}

// Watch delivers an initial full snapshot on every connection. It returns on
// disconnect; the consumer owns retry and invalidation of observed readiness.
func (c *Client) Watch(ctx context.Context, receive func(*pb.BrokerStatus)) error {
	stream, err := c.wire.WatchStatus(ctx, &pb.StatusRequest{})
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	for {
		status, err := stream.Receive()
		if err != nil {
			return err
		}
		receive(status)
	}
}

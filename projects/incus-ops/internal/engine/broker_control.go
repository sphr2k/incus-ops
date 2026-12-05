package engine

import (
	"context"
	"os"
	"time"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// Once RPC observation is configured, a disconnect never falls back to a
// previously written ACK. Power guards query the live broker independently.
func readBrokerAck(ctx context.Context, rpc *brokercontrol.Client, legacy *os.Root, expected policy.Revision) (policy.Ack, error) {
	if rpc == nil {
		return policy.ReadAck(legacy)
	}
	status, err := rpc.GetStatus(ctx)
	if err != nil {
		return policy.Ack{}, brokercontrol.ErrInvalidStatus
	}
	return brokercontrol.Ack(status, expected, time.Now(), brokerAckMaxAge)
}

// Watch events only invalidate COSI observations. sync and power guards use
// complete live snapshots, not the stream as an authority or event journal.
func watchBroker(ctx context.Context, rpc *brokercontrol.Client, updates chan<- struct{}) {
	notify := func() {
		select {
		case updates <- struct{}{}:
		default:
		}
	}
	delay := 250 * time.Millisecond
	for ctx.Err() == nil {
		_ = rpc.Watch(ctx, func(*pb.BrokerStatus) {
			delay = 250 * time.Millisecond
			notify()
		})
		notify()
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, 5*time.Second)
	}
}

func readBrokerRefresh(ctx context.Context, rpc *brokercontrol.Client, legacy *os.Root, expected policy.Revision) (policy.RefreshReport, error) {
	if legacy != nil {
		return policy.ReadRefreshReport(legacy)
	}
	if rpc == nil {
		return policy.RefreshReport{}, brokercontrol.ErrInvalidStatus
	}
	status, err := rpc.GetStatus(ctx)
	if err != nil {
		return policy.RefreshReport{}, brokercontrol.ErrInvalidStatus
	}
	return brokercontrol.RefreshReport(status, expected, time.Now(), brokerAckMaxAge)
}

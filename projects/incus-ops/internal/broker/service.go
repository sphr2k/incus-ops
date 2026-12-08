package broker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

// TCPControlConfig opts into a dedicated mutually authenticated control listener.
// The control directory is still needed for the separate local DNS socket.
type TCPControlConfig struct {
	Address        string
	Identity       tls.Certificate
	ClientRoots    *x509.CertPool
	ReconcilerPins []brokercontrol.PeerPin
}

type ServiceConfig struct {
	TCPControl        *TCPControlConfig
	ControlDir        string
	ImportPolicyDir   string
	CredentialsDir    string
	CertExportDir     string
	StateDir          string
	SocketDir         string
	RegistrySocketDir string
	RegistryAllowlist string
	Epoch             uuid.UUID
	InitializeState   bool
	BootstrapIdentity string
	Metrics           *telemetry.Broker
}

const policyPoll = 2 * time.Second

// Run serves the accepted policy until shutdown. Status receives only generic
// readiness transitions and can be nil.
func Run(ctx context.Context, cfg ServiceConfig, provider Provider, status func(string)) error {
	if cfg.ControlDir == "" {
		return errors.New("broker runtime requires the control socket")
	}
	return run(ctx, cfg, provider, status)
}

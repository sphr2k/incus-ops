package broker

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

type ServiceConfig struct {
	ControlDir        string
	ImportPolicyDir   string
	CredentialsDir    string
	PolicyDir         string
	AckDir            string
	StateDir          string
	SocketDir         string
	RegistrySocketDir string
	RegistryAllowlist string
	Epoch             uuid.UUID
	InitializeState   bool
	BootstrapIdentity string
	Metrics           *telemetry.Broker
}

const (
	policyPoll   = 2 * time.Second
	ackHeartbeat = 8 * time.Second
)

// Run serves the accepted policy until shutdown. Status receives only generic
// readiness transitions and can be nil.
func Run(ctx context.Context, cfg ServiceConfig, provider Provider, status func(string)) error {
	return run(ctx, cfg, provider, status)
}

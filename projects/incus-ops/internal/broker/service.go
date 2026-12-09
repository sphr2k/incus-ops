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
	Address         string
	Scope           brokercontrol.Scope
	Identity        tls.Certificate
	ClientRoots     *x509.CertPool
	ReconcilerPins  []brokercontrol.PeerPin
	Trust           *brokercontrol.PeerTrust
	CredentialPaths []string
}

func (c *TCPControlConfig) resolvedScope() brokercontrol.Scope {
	if c == nil {
		return brokercontrol.Scope{}
	}
	if c.Trust != nil {
		return c.Trust.Scope()
	}
	return c.Scope
}

func (c *TCPControlConfig) tlsConfig() (*tls.Config, *brokercontrol.PeerTrust, brokercontrol.Scope, error) {
	if c == nil {
		return nil, nil, brokercontrol.Scope{}, nil
	}
	trust := c.Trust
	if trust != nil {
		scope := trust.Scope()
		if c.Scope.Valid() && c.Scope != scope {
			return nil, nil, brokercontrol.Scope{}, errors.New("broker TCP control scope does not match trust identity")
		}
		cfg, err := brokercontrol.TCPTLSConfigWithTrust(trust)
		return cfg, trust, scope, err
	}
	if !c.Scope.Valid() {
		return nil, nil, brokercontrol.Scope{}, errors.New("broker control requires deployment and member enrollment")
	}
	trust, err := brokercontrol.NewPeerTrust(
		brokercontrol.BrokerIdentity(c.Scope.Deployment, c.Scope.Member),
		brokercontrol.ReconcilerIdentity(c.Scope.Deployment),
		c.Identity, c.ClientRoots, c.ReconcilerPins,
	)
	if err != nil {
		return nil, nil, brokercontrol.Scope{}, err
	}
	cfg, err := brokercontrol.TCPTLSConfigWithTrust(trust)
	return cfg, trust, c.Scope, err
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

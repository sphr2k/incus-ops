package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"flag"
	"os"
	"path/filepath"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/broker"
	"github.com/sphr2k/incus-ops/internal/brokercontrol"
)

type tcpControlFlags struct {
	address, deployment, member, cert, key, ca string
	pins                                       []brokercontrol.PeerPin
}

func (f *tcpControlFlags) anySet() bool {
	return f.address != "" || f.deployment != "" || f.member != "" || f.cert != "" || f.key != "" || f.ca != "" || len(f.pins) > 0
}

func (f *tcpControlFlags) register(flags *flag.FlagSet) {
	flags.StringVar(&f.address, "control-listen", "", "Explicit private IP:port for mTLS broker control")
	flags.StringVar(&f.deployment, "control-deployment", "", "Deployment UUID for broker control identity")
	flags.StringVar(&f.member, "control-member", "", "Enrolled member UUID for broker control identity")
	flags.StringVar(&f.cert, "control-tls-cert", "", "Absolute broker certificate PEM path")
	flags.StringVar(&f.key, "control-tls-key", "", "Absolute broker private key PEM path")
	flags.StringVar(&f.ca, "control-client-ca", "", "Absolute reconciler trust roots PEM path")
	flags.Func("control-reconciler-pin", "Allowed reconciler leaf certificate SHA-256 in hex (repeatable)", func(value string) error {
		return appendControlPin(&f.pins, value)
	})
}

func (f tcpControlFlags) config() (*broker.TCPControlConfig, error) {
	if !f.anySet() {
		return nil, nil
	}
	deployment, err := uuid.Parse(f.deployment)
	if err != nil || deployment == uuid.Nil {
		return nil, errors.New("broker TCP control requires a deployment UUID")
	}
	member, err := uuid.Parse(f.member)
	if err != nil || member == uuid.Nil {
		return nil, errors.New("broker TCP control requires a member enrollment UUID")
	}
	if f.address == "" || !filepath.IsAbs(f.cert) || !filepath.IsAbs(f.key) || !filepath.IsAbs(f.ca) || len(f.pins) == 0 {
		return nil, errors.New("broker TCP control requires an address, deployment/member UUIDs, absolute TLS files and a peer certificate pin")
	}
	identity, err := tls.LoadX509KeyPair(f.cert, f.key)
	if err != nil {
		return nil, errors.New("cannot load broker control TLS identity")
	}
	pem, err := os.ReadFile(f.ca)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("cannot load broker control peer CA")
	}
	return &broker.TCPControlConfig{
		Address:         f.address,
		Scope:           brokercontrol.Scope{Deployment: deployment, Member: member},
		Identity:        identity,
		ClientRoots:     roots,
		ReconcilerPins:  f.pins,
		CredentialPaths: []string{f.cert, f.key, f.ca},
	}, nil
}

func appendControlPin(pins *[]brokercontrol.PeerPin, value string) error {
	var pin brokercontrol.PeerPin
	if len(value) != hex.EncodedLen(len(pin)) {
		return errors.New("invalid control peer certificate pin")
	}
	if _, err := hex.Decode(pin[:], []byte(value)); err != nil || pin == (brokercontrol.PeerPin{}) {
		return errors.New("invalid control peer certificate pin")
	}
	*pins = append(*pins, pin)
	return nil
}

func (f *tcpControlFlags) registerClient(flags *flag.FlagSet) {
	flags.StringVar(&f.address, "control-url", "", "HTTPS origin of the enrolled broker")
	flags.StringVar(&f.deployment, "control-deployment", "", "Deployment UUID for broker control identity")
	flags.StringVar(&f.member, "control-member", "", "Enrolled member UUID for broker control identity")
	flags.StringVar(&f.cert, "control-tls-cert", "", "Absolute reconciler certificate PEM path")
	flags.StringVar(&f.key, "control-tls-key", "", "Absolute reconciler private key PEM path")
	flags.StringVar(&f.ca, "control-server-ca", "", "Absolute broker trust roots PEM path")
	flags.Func("control-broker-pin", "Allowed broker leaf certificate SHA-256 in hex (repeatable)", func(value string) error {
		return appendControlPin(&f.pins, value)
	})
}

func (f tcpControlFlags) client() (*brokercontrol.Client, error) {
	cfg, err := f.config()
	if err != nil || cfg == nil {
		return nil, err
	}
	return brokercontrol.NewTCPClient(cfg.Address, cfg.Scope, cfg.Identity, cfg.ClientRoots, cfg.ReconcilerPins)
}

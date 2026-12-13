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
	// Self-signed pinned identity (ADR-042): the broker's own key, the
	// certificate it publishes for the reconciler, and the reconciler pins
	// the reconciler writes for it.
	selfKey, selfCert, pinsFile string
	listenInterface             string
}

func (f *tcpControlFlags) anySet() bool {
	return f.address != "" || f.deployment != "" || f.member != "" || f.cert != "" || f.key != "" || f.ca != "" || len(f.pins) > 0 ||
		f.selfKey != "" || f.selfCert != "" || f.pinsFile != "" || f.listenInterface != ""
}

func (f *tcpControlFlags) register(flags *flag.FlagSet) {
	flags.StringVar(&f.address, "control-listen", "", "Explicit private IP:port for mTLS broker control")
	flags.StringVar(&f.listenInterface, "control-interface", "", "Management interface with a private address for pinned mTLS broker control")
	flags.StringVar(&f.deployment, "control-deployment", "", "Deployment UUID for broker control identity")
	flags.StringVar(&f.member, "control-member", "", "Enrolled member UUID for broker control identity")
	flags.StringVar(&f.cert, "control-tls-cert", "", "Absolute broker certificate PEM path")
	flags.StringVar(&f.key, "control-tls-key", "", "Absolute broker private key PEM path")
	flags.StringVar(&f.ca, "control-client-ca", "", "Absolute reconciler trust roots PEM path")
	flags.Func("control-reconciler-pin", "Allowed reconciler leaf certificate SHA-256 in hex (repeatable)", func(value string) error {
		return appendControlPin(&f.pins, value)
	})
	flags.StringVar(&f.selfKey, "control-self-signed-key", "", "Absolute path of the broker's own control key, created once on its private state volume")
	flags.StringVar(&f.selfCert, "control-self-signed-cert", "", "Absolute path where the broker publishes its self-signed control certificate")
	flags.StringVar(&f.pinsFile, "control-reconciler-pins", "", "Absolute path of the reconciler pin file, reloaded when it changes")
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
	if f.selfKey != "" || f.selfCert != "" || f.pinsFile != "" || f.listenInterface != "" {
		return f.selfSignedConfig(deployment, member)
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

// selfSignedConfig loads or creates the broker's own key, publishes the
// self-signed certificate derived from it and trusts the reconciler by the
// pins in the pin file only. The key never leaves the state volume.
func (f tcpControlFlags) selfSignedConfig(deployment, member uuid.UUID) (*broker.TCPControlConfig, error) {
	if (f.address == "") == (f.listenInterface == "") || !filepath.IsAbs(f.selfKey) || !filepath.IsAbs(f.selfCert) || !filepath.IsAbs(f.pinsFile) ||
		f.cert != "" || f.key != "" || f.ca != "" || len(f.pins) > 0 {
		return nil, errors.New("broker self-signed control requires an address or management interface, deployment/member UUIDs and absolute key, certificate and pin files, and no CA-based TLS flags")
	}
	key, err := brokercontrol.LoadOrCreateControlKey(f.selfKey)
	if err != nil {
		return nil, errors.New("cannot load or create the broker control key")
	}
	local := brokercontrol.BrokerIdentity(deployment, member)
	identity, certificate, err := brokercontrol.SelfSignedIdentity(local, key)
	if err != nil {
		return nil, err
	}
	if err := brokercontrol.WriteControlFile(f.selfCert, certificate, 0o644); err != nil {
		return nil, errors.New("cannot publish the broker control certificate")
	}
	trust, err := brokercontrol.NewPinnedPeerTrust(local, brokercontrol.ReconcilerIdentity(deployment), identity, nil)
	if err != nil {
		return nil, err
	}
	if _, err := brokercontrol.WatchPinsFile(trust, f.pinsFile); err != nil {
		return nil, errors.New("cannot load the reconciler pin file")
	}
	return &broker.TCPControlConfig{
		Address:         f.address,
		Interface:       f.listenInterface,
		Scope:           brokercontrol.Scope{Deployment: deployment, Member: member},
		Trust:           trust,
		CredentialPaths: []string{f.selfKey, f.selfCert, f.pinsFile},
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
	flags.StringVar(&f.selfKey, "control-self-signed-key", "", "Absolute path of the retained reconciler control key")
	flags.Func("control-broker-pin", "Allowed broker leaf certificate SHA-256 in hex (repeatable)", func(value string) error {
		return appendControlPin(&f.pins, value)
	})
}

func (f tcpControlFlags) client() (*brokercontrol.Client, error) {
	if f.selfKey != "" {
		return f.pinnedClient()
	}
	cfg, err := f.config()
	if err != nil || cfg == nil {
		return nil, err
	}
	return brokercontrol.NewTCPClient(cfg.Address, cfg.Scope, cfg.Identity, cfg.ClientRoots, cfg.ReconcilerPins)
}

func (f tcpControlFlags) pinnedClient() (*brokercontrol.Client, error) {
	deployment, deploymentErr := uuid.Parse(f.deployment)
	member, memberErr := uuid.Parse(f.member)
	if deploymentErr != nil || memberErr != nil || deployment == uuid.Nil || member == uuid.Nil ||
		f.address == "" || len(f.pins) == 0 || f.ca != "" || f.cert != "" || f.key != "" {
		return nil, errors.New("pinned broker control requires an HTTPS origin, deployment/member UUIDs and a broker pin, without CA-based TLS flags")
	}
	key, err := brokercontrol.LoadControlKey(f.selfKey)
	if err != nil {
		return nil, errors.New("cannot load the retained reconciler control key")
	}
	local := brokercontrol.ReconcilerIdentity(deployment)
	identity, _, err := brokercontrol.SelfSignedIdentity(local, key)
	if err != nil {
		return nil, err
	}
	trust, err := brokercontrol.NewPinnedPeerTrust(local, brokercontrol.BrokerIdentity(deployment, member), identity, f.pins)
	if err != nil {
		return nil, err
	}
	return brokercontrol.NewTCPClientWithTrust(f.address, trust)
}

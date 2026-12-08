package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"flag"
	"os"
	"path/filepath"

	"github.com/sphr2k/incus-ops/internal/broker"
	"github.com/sphr2k/incus-ops/internal/brokercontrol"
)

type tcpControlFlags struct {
	address, cert, key, ca string
	pins                   []brokercontrol.PeerPin
}

func (f *tcpControlFlags) register(flags *flag.FlagSet) {
	flags.StringVar(&f.address, "control-listen", "", "Explicit private IP:port for mTLS broker control")
	flags.StringVar(&f.cert, "control-tls-cert", "", "Absolute broker certificate PEM path")
	flags.StringVar(&f.key, "control-tls-key", "", "Absolute broker private key PEM path")
	flags.StringVar(&f.ca, "control-client-ca", "", "Absolute reconciler trust roots PEM path")
	flags.Func("control-reconciler-pin", "Allowed reconciler leaf certificate SHA-256 in hex (repeatable)", func(value string) error {
		var pin brokercontrol.PeerPin
		if len(value) != hex.EncodedLen(len(pin)) {
			return errors.New("invalid reconciler certificate pin")
		}
		n, err := hex.Decode(pin[:], []byte(value))
		if err != nil || n != len(pin) || pin == (brokercontrol.PeerPin{}) {
			return errors.New("invalid reconciler certificate pin")
		}
		f.pins = append(f.pins, pin)
		return nil
	})
}

func (f tcpControlFlags) config() (*broker.TCPControlConfig, error) {
	if f.address == "" && f.cert == "" && f.key == "" && f.ca == "" && len(f.pins) == 0 {
		return nil, nil
	}
	if f.address == "" || !filepath.IsAbs(f.cert) || !filepath.IsAbs(f.key) || !filepath.IsAbs(f.ca) || len(f.pins) == 0 {
		return nil, errors.New("broker TCP control requires a listen address, absolute TLS files and a reconciler certificate pin")
	}
	identity, err := tls.LoadX509KeyPair(f.cert, f.key)
	if err != nil {
		return nil, errors.New("cannot load broker control TLS identity")
	}
	pem, err := os.ReadFile(f.ca)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("cannot load broker control client CA")
	}
	return &broker.TCPControlConfig{Address: f.address, Identity: identity, ClientRoots: roots, ReconcilerPins: f.pins}, nil
}

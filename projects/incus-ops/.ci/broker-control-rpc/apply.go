package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func main() {
	if err := apply(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func apply() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args := os.Args[1:]
	switch {
	case len(args) == 3 && args[0] == "key":
		key, err := brokercontrol.LoadOrCreateControlKey(args[1])
		if err != nil {
			return err
		}
		cert, _, err := brokercontrol.SelfSignedIdentity(brokercontrol.ReconcilerIdentity(uuid.MustParse(args[2])), key)
		if err != nil {
			return err
		}
		fmt.Printf("%x\n", brokercontrol.PinOf(cert.Certificate[0]))
		return nil
	case len(args) == 4 && args[0] == "pin":
		data, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		pin, err := brokercontrol.PinnedCertificate(brokercontrol.BrokerIdentity(uuid.MustParse(args[2]), uuid.MustParse(args[3])), data)
		if err != nil {
			return err
		}
		fmt.Printf("%x\n", pin)
		return nil
	case (len(args) == 7 || (len(args) == 8 && args[7] == "status")) && args[0] == "tcp":
		client, err := pinnedClient(args[1], args[2], args[3], args[4], args[5])
		if err != nil {
			return err
		}
		defer client.Close()
		return applyPolicy(ctx, client, uuid.MustParse(args[6]), len(args) == 8 && args[7] == "status")
	case len(args) == 3 && args[2] == "legacy":
		bundle := policy.Bundle{Version: policy.Version, Epoch: uuid.MustParse(args[1]), Generation: 1, Bindings: []policy.Binding{}}
		data, _, err := bundle.Encode()
		if err != nil {
			return err
		}
		return os.WriteFile(args[0], data, 0600)
	case len(args) == 3 && args[2] == "status":
		client, err := brokercontrol.NewClient(args[0])
		if err != nil {
			return err
		}
		defer client.Close()
		return applyPolicy(ctx, client, uuid.MustParse(args[1]), true)
	default:
		return fmt.Errorf("invalid broker fixture command")
	}
}

func pinnedClient(origin, deployment, member, keyPath, pin string) (*brokercontrol.Client, error) {
	local := brokercontrol.ReconcilerIdentity(uuid.MustParse(deployment))
	remote := brokercontrol.BrokerIdentity(local.Deployment, uuid.MustParse(member))
	key, err := brokercontrol.LoadControlKey(keyPath)
	if err != nil {
		return nil, err
	}
	identity, _, err := brokercontrol.SelfSignedIdentity(local, key)
	if err != nil {
		return nil, err
	}
	pins, err := brokercontrol.ParsePins([]byte(pin))
	if err != nil {
		return nil, err
	}
	trust, err := brokercontrol.NewPinnedPeerTrust(local, remote, identity, pins)
	if err != nil {
		return nil, err
	}
	return brokercontrol.NewTCPClientWithTrust(origin, trust)
}

func applyPolicy(ctx context.Context, client *brokercontrol.Client, epoch uuid.UUID, statusOnly bool) error {
	bundle := policy.Bundle{Version: policy.Version, Epoch: epoch, Generation: 1, Bindings: []policy.Binding{}}
	data, revision, err := bundle.Encode()
	if err != nil {
		return err
	}
	if statusOnly {
		status, err := client.GetStatus(ctx)
		if err != nil {
			return err
		}
		ack, session, err := brokercontrol.Current(status, bundle.Epoch, time.Now(), time.Minute)
		if err != nil {
			return err
		}
		fmt.Printf("%s %d %s\n", session, ack.Generation, ack.Hash)
		return nil
	}
	return client.ApplyPolicy(ctx, data, revision)
}

package main

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/engine"
	"github.com/sphr2k/incus-ops/internal/incusapi"
)

func (f tcpControlFlags) managedScope(cfg engine.Config) (brokercontrol.Scope, error) {
	member, err := uuid.Parse(f.member)
	if err != nil || member == uuid.Nil || f.selfKey != brokercontrol.ReconcilerKeyPath(cfg.Certificates.StorageDir) ||
		f.address != "" || f.deployment != "" || f.ca != "" || f.cert != "" || f.key != "" ||
		len(f.pins) != 0 || cfg.BrokerPolicy.ControlDir != "" || cfg.Launch.Pool == "" {
		return brokercontrol.Scope{}, errors.New("invalid managed broker control settings")
	}
	expected := cfg.ControllerID
	if cfg.Cluster != nil {
		expected = cfg.Cluster.PrimaryEnrollment()
	}
	if member != expected {
		return brokercontrol.Scope{}, errors.New("managed broker identity does not match the reconciler's primary member")
	}
	return brokercontrol.Scope{Deployment: cfg.ControllerID, Member: member}, nil
}

func (f tcpControlFlags) managedClient(ctx context.Context, cfg engine.Config, name string, scope brokercontrol.Scope, publish bool) (*brokercontrol.Client, error) {
	target := cfg.Incus
	if cfg.Cluster != nil {
		target.ClusterMember = cfg.Cluster.StandaloneMember
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	native, err := incusapi.Connect(ctx, target)
	if err != nil {
		return nil, err
	}
	defer native.Close()
	writer, err := incusapi.NewWriter(native)
	if err != nil {
		return nil, err
	}
	var publishPin func(context.Context) error
	if publish {
		identity, err := engine.ReconcilerControlIdentity(cfg.Certificates.StorageDir, cfg.ControllerID)
		if err != nil {
			return nil, err
		}
		exchange, err := writer.RetainedBootstrapVolume(ctx, cfg.Launch.Pool, incusapi.BrokerExchangeVolume, cfg.ControllerID)
		if err != nil {
			return nil, err
		}
		pin := brokercontrol.PinOf(identity.Certificate[0])
		publishPin = func(ctx context.Context) error { return exchange.PublishReconcilerPin(ctx, pin) }
	}
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	for {
		probe, err := writer.ObservePinnedBrokerControl(ctx, name, incusapi.BrokerControlInterface, cfg.Launch.Pool, f.selfKey, scope)
		if err == nil {
			if publishPin != nil {
				if err := publishPin(ctx); err != nil {
					return nil, err
				}
			}
			flags := f
			flags.address, flags.deployment = probe.URL, probe.Deployment.String()
			if err := appendControlPin(&flags.pins, probe.BrokerPins[0]); err != nil {
				return nil, err
			}
			client, err := flags.pinnedClient()
			if err != nil {
				return nil, err
			}
			if _, err := client.GetStatus(ctx); err == nil {
				return client, nil
			}
			client.Close()
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("managed broker did not publish its pinned control endpoint")
		case <-timer.C:
		}
	}
}

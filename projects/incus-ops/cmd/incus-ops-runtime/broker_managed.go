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

func (f tcpControlFlags) managedClient(ctx context.Context, cfg engine.Config, name string) (*brokercontrol.Client, error) {
	member, err := uuid.Parse(f.member)
	if err != nil || member == uuid.Nil || f.selfKey != brokercontrol.ReconcilerKeyPath(cfg.Certificates.StorageDir) ||
		f.address != "" || f.deployment != "" || f.ca != "" || f.cert != "" || f.key != "" ||
		len(f.pins) != 0 || cfg.BrokerPolicy.ControlDir != "" || cfg.Launch.Pool == "" {
		return nil, errors.New("invalid managed broker control settings")
	}
	expected := cfg.ControllerID
	target := cfg.Incus
	if cfg.Cluster != nil {
		expected = uuid.Nil
		target.ClusterMember = cfg.Cluster.StandaloneMember
		for _, item := range cfg.Cluster.Members {
			if item.Name == target.ClusterMember {
				expected = item.Enrollment
				break
			}
		}
	}
	if member != expected {
		return nil, errors.New("managed broker identity does not match the reconciler's primary member")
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
	identity, err := engine.ReconcilerControlIdentity(cfg.Certificates.StorageDir, cfg.ControllerID)
	if err != nil {
		return nil, err
	}
	exchange, err := writer.RetainedBootstrapVolume(ctx, cfg.Launch.Pool, incusapi.BrokerExchangeVolume, cfg.ControllerID)
	if err != nil {
		return nil, err
	}
	scope := brokercontrol.Scope{Deployment: cfg.ControllerID, Member: member}
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	for {
		probe, err := writer.ObservePinnedBrokerControl(ctx, name, incusapi.BrokerControlInterface, cfg.Launch.Pool, f.selfKey, scope)
		if err == nil {
			if err := exchange.PublishReconcilerPin(ctx, brokercontrol.PinOf(identity.Certificate[0])); err != nil {
				return nil, err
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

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
	bundle := policy.Bundle{Version: policy.Version, Epoch: uuid.MustParse(os.Args[2]), Generation: 1, Bindings: []policy.Binding{}}
	data, revision, err := bundle.Encode()
	if err != nil {
		return err
	}
	if len(os.Args) > 3 && os.Args[3] == "legacy" {
		return os.WriteFile(os.Args[1], data, 0600)
	}
	client, err := brokercontrol.NewClient(os.Args[1])
	if err != nil {
		return err
	}
	defer client.Close()
	if len(os.Args) > 3 && os.Args[3] == "status" {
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

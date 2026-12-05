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
	client, err := brokercontrol.NewClient(os.Args[1])
	if err != nil {
		return err
	}
	defer client.Close()
	bundle := policy.Bundle{Version: policy.Version, Epoch: uuid.MustParse(os.Args[2]), Generation: 1, Bindings: []policy.Binding{}}
	data, revision, err := bundle.Encode()
	if err != nil {
		return err
	}
	return client.ApplyPolicy(ctx, data, revision)
}

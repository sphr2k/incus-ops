//go:build !linux && !darwin

package broker

import (
	"context"
	"errors"
)

func run(context.Context, ServiceConfig, Provider, func(string)) error {
	return errors.New("broker Unix socket volumes require Linux or macOS")
}

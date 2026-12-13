package broker

import (
	"context"
	"errors"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	maxResponseBytes  = policy.MaxResolutionBody
	maxSelectionBytes = 8 << 10
)

var (
	ErrProviderUnavailable = errors.New("provider unavailable")
	ErrProviderResponse    = errors.New("invalid provider response")
	ErrSecretMissing       = errors.New("required secret missing")
)

// Provider injects values into in-process broker tests. The broker runtime
// receives resolved material through its authenticated management listener.
type Provider interface {
	Resolve(context.Context, []string) (map[string]string, error)
}

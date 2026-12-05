//go:build !linux && !darwin

package broker

import "github.com/sphr2k/incus-ops/internal/policy"

func readLocalCredential(string, policy.LocalSource, string, int) ([]byte, error) {
	return nil, ErrProviderUnavailable
}

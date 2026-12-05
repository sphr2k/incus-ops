//go:build !linux && !darwin

package policy

import (
	"errors"
	"os"
)

func LockWriter(*os.Root) (*os.File, error) {
	return nil, errors.New("broker policy volume locks require Linux or macOS")
}

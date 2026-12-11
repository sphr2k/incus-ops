//go:build !linux && !darwin

package policy

import (
	"errors"
	"os"
)

func LockWriter(*os.Root) (*os.File, error) {
	return nil, errors.New("broker policy volume locks require Linux or macOS")
}

func LockFile(*os.Root, string) (*os.File, error) {
	return nil, errors.New("handoff transition locks require Linux or macOS")
}

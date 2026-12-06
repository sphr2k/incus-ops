//go:build !linux

package main

import (
	"fmt"
	"io"
)

func prepareOCI(_ []string, stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "OCI conversion requires an isolated Linux worker")
	return 2
}

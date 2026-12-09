//go:build !linux

package initwrap

import "os"

func privateTmpfs(_ *os.Root, _ os.FileInfo) bool { return false }

func isTmpfsMount(*os.Root, os.FileInfo) bool { return false }

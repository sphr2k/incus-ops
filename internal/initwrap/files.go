package initwrap

import (
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/sphr2k/incus-ops/internal/policy"
)

var ErrSecretFiles = errors.New("private secret file mount is unavailable")

// writeSecretFiles requires a pre-mounted application-owned tmpfs. The
// returned cleanup runs on exec failure; successful exec retains the files
// until the instance's temporary mount disappears.
func writeSecretFiles(values map[string]string) (func(), error) {
	for target := range values {
		if !policy.ValidSecretFile(target) {
			return nil, ErrSecretFiles
		}
	}
	info, err := os.Lstat(policy.SecretDirectory)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, ErrSecretFiles
	}
	root, err := os.OpenRoot(policy.SecretDirectory)
	if err != nil {
		return nil, ErrSecretFiles
	}
	if !privateTmpfs(root, info) {
		_ = root.Close()
		return nil, ErrSecretFiles
	}

	var created []string
	cleanup := func() {
		for _, name := range created {
			_ = root.Remove(name)
		}
		_ = root.Close()
	}
	for _, target := range slices.Sorted(maps.Keys(values)) {
		name := filepath.Base(target)
		file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
		if err != nil {
			cleanup()
			return nil, ErrSecretFiles
		}
		created = append(created, name)
		value := values[target]
		written, err := io.WriteString(file, value)
		if closeErr := file.Close(); err != nil || closeErr != nil || written != len(value) {
			cleanup()
			return nil, ErrSecretFiles
		}
	}
	return cleanup, nil
}

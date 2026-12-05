//go:build linux || darwin

package broker

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func readLocalCredential(root string, source policy.LocalSource, key string, limit int) ([]byte, error) {
	if !filepath.IsAbs(root) || !source.Valid() || !policy.ValidFileKey(key) || limit < 0 {
		return nil, ErrProviderUnavailable
	}
	const directoryFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(root, directoryFlags, 0)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	defer func() { _ = unix.Close(fd) }()
	for part := range strings.SplitSeq(source.Volume+"/"+source.Directory, "/") {
		next, err := unix.Openat(fd, part, directoryFlags, 0)
		if err != nil {
			return nil, ErrProviderUnavailable
		}
		_ = unix.Close(fd)
		fd = next
	}
	var directory unix.Stat_t
	if unix.Fstat(fd, &directory) != nil || directory.Uid != source.UID || directory.Gid != source.GID ||
		directory.Mode&0o7777 != 0o700 {
		return nil, ErrProviderDenied
	}
	child, err := unix.Openat(fd, key, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrSecretMissing
	}
	file := os.NewFile(uintptr(child), "credential")
	defer func() { _ = file.Close() }()
	var value unix.Stat_t
	if unix.Fstat(child, &value) != nil || value.Uid != source.UID || value.Gid != source.GID ||
		value.Mode&unix.S_IFMT != unix.S_IFREG || value.Mode&0o7777 != 0o400 || value.Nlink != 1 {
		return nil, ErrProviderDenied
	}
	raw, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil || len(raw) > limit {
		clear(raw)
		return nil, ErrProviderResponse
	}
	return raw, nil
}

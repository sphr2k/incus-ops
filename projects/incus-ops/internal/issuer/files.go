package issuer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The issuer keeps CertMagic's file storage conventions: directories 0700,
// files 0600, every file replaced atomically through a synced temporary file
// in the same directory.

func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("cannot create the internal issuer directory")
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return errors.New("the internal issuer path is not a directory")
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return errors.New("cannot restrict the internal issuer directory")
		}
	}
	return nil
}

// writePrivate replaces path with data, mode 0600, so readers see the old or
// the new content, never a part.
func writePrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, tempPrefix)
	if err != nil {
		return fmt.Errorf("cannot stage %s", filepath.Base(path))
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	_, writeErr := temp.Write(data)
	if err := errors.Join(temp.Chmod(0o600), writeErr, temp.Sync(), temp.Close()); err != nil {
		return fmt.Errorf("cannot write %s", filepath.Base(path))
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return fmt.Errorf("cannot publish %s", filepath.Base(path))
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return errors.New("cannot sync the internal issuer directory")
	}
	if err := errors.Join(d.Sync(), d.Close()); err != nil {
		return errors.New("cannot sync the internal issuer directory")
	}
	return nil
}

// removeStaging deletes staging leftovers of an interrupted CA bootstrap.
func removeStaging(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return errors.New("cannot read the internal issuer directory")
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), tempPrefix) {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return errors.New("cannot remove internal issuer staging files")
			}
		}
	}
	return nil
}

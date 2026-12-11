package issuer

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// The issuer keeps CertMagic's file storage conventions: directories 0700,
// files 0600, every file replaced atomically through a synced temporary file
// in the same directory, and every new directory entry synced in its parent.

// privateDir ensures dir exists with mode 0700. Directories it creates,
// including missing parents, get mode 0700 and are synced in their parent so
// the new entry survives a crash. Existing parents are left as they are.
func privateDir(dir string) error { return makeDir(dir, true) }

func makeDir(dir string, restrict bool) error {
	if info, err := os.Stat(dir); err == nil {
		if !info.IsDir() {
			return errors.New("the internal issuer path is not a directory")
		}
		if restrict && info.Mode().Perm() != 0o700 {
			if err := os.Chmod(dir, 0o700); err != nil {
				return errors.New("cannot restrict the internal issuer directory")
			}
		}
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return errors.New("cannot read the internal issuer directory")
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		if err := makeDir(parent, false); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return errors.New("cannot create the internal issuer directory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return errors.New("cannot restrict the internal issuer directory")
	}
	return syncDir(parent)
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

// lockDir takes the exclusive open lock of an issuer directory, retrying
// briefly while another opener holds it.
func lockDir(dir string) (func(), error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.New("cannot open the internal issuer directory")
	}
	defer func() { _ = root.Close() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		file, err := policy.LockFile(root, lockFile)
		if err == nil {
			return func() { _ = file.Close() }, nil
		}
		if time.Now().After(deadline) {
			return nil, errors.New("the internal issuer directory is locked by another opener")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// removeStaging deletes staging leftovers of an interrupted CA bootstrap or
// leaf write. The caller holds the directory lock.
func removeStaging(dir string) error {
	dirs := []string{dir}
	if leaves, err := os.ReadDir(filepath.Join(dir, certificatesDir)); err == nil {
		for _, leaf := range leaves {
			if leaf.IsDir() {
				dirs = append(dirs, filepath.Join(dir, certificatesDir, leaf.Name()))
			}
		}
	}
	for _, current := range dirs {
		entries, err := os.ReadDir(current)
		if err != nil {
			return errors.New("cannot read the internal issuer directory")
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), tempPrefix) {
				if err := os.RemoveAll(filepath.Join(current, entry.Name())); err != nil {
					return errors.New("cannot remove internal issuer staging files")
				}
			}
		}
	}
	return nil
}

package initwrap

import (
	"crypto/rand"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sphr2k/incus-ops/internal/policy"
)

var ErrSecretFiles = errors.New("private secret file mount is unavailable")

// writeSecretFiles requires pre-mounted application-owned tmpfs mount roots.
// When replace is false (startup), files are created exclusively and cleanup
// removes them on exec failure. When replace is true (Live materialize), files
// are written to temp files and atomically renamed into place.
func writeMaterializedFiles(mountRoots []string, staticFiles, secretFiles map[string]string, replace bool) (func(), error) {
	all := make(map[string]string, len(staticFiles)+len(secretFiles))
	for k, v := range staticFiles {
		all[k] = v
	}
	for k, v := range secretFiles {
		all[k] = v
	}
	if len(all) == 0 {
		return func() {}, nil
	}

	roots := slices.Clone(mountRoots)
	if len(roots) == 0 {
		roots = []string{policy.SecretDirectory}
	}
	// Sort longest prefix first so nested mount roots match accurately.
	slices.SortFunc(roots, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})

	opened := make(map[string]*os.Root, len(roots))
	closeRoots := func() {
		for _, r := range opened {
			_ = r.Close()
		}
	}
	for _, dir := range roots {
		if policy.IsShmSecretRoot(dir) {
			if err := ensureShmRoot(dir); err != nil {
				closeRoots()
				return nil, ErrSecretFiles
			}
		}
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			closeRoots()
			return nil, ErrSecretFiles
		}
		r, err := os.OpenRoot(dir)
		if err != nil {
			closeRoots()
			return nil, ErrSecretFiles
		}
		if !privateTmpfs(r, info) {
			_ = r.Close()
			closeRoots()
			return nil, ErrSecretFiles
		}
		opened[dir] = r
	}

	matchRoot := func(target string) (string, string, bool) {
		for _, dir := range roots {
			if rel, ok := strings.CutPrefix(target, dir+"/"); ok && rel != "" {
				return dir, rel, true
			}
		}
		return "", "", false
	}

	type writtenEntry struct {
		rootDir string
		rel     string
	}
	var created []writtenEntry
	cleanup := func() {
		if !replace {
			for _, item := range created {
				_ = opened[item.rootDir].Remove(item.rel)
			}
		}
		closeRoots()
	}

	for _, target := range slices.Sorted(maps.Keys(all)) {
		if !policy.ValidSecretFile(target) {
			cleanup()
			return nil, ErrSecretFiles
		}
		rootDir, rel, ok := matchRoot(target)
		if !ok {
			cleanup()
			return nil, ErrSecretFiles
		}
		r := opened[rootDir]
		if parent := filepath.Dir(rel); parent != "." {
			if err := mkdirAllRoot(r, parent, 0o700); err != nil {
				cleanup()
				return nil, ErrSecretFiles
			}
		}
		value := all[target]
		if replace {
			if err := writeAtomicRoot(r, rel, value, 0o400); err != nil {
				cleanup()
				return nil, ErrSecretFiles
			}
		} else {
			file, err := r.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o400)
			if err != nil {
				cleanup()
				return nil, ErrSecretFiles
			}
			created = append(created, writtenEntry{rootDir: rootDir, rel: rel})
			written, err := io.WriteString(file, value)
			if closeErr := file.Close(); err != nil || closeErr != nil || written != len(value) {
				cleanup()
				return nil, ErrSecretFiles
			}
		}
	}
	return cleanup, nil
}

func mkdirAllRoot(root *os.Root, rel string, perm os.FileMode) error {
	parts := strings.Split(rel, "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return ErrSecretFiles
		}
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		if err := root.Mkdir(cur, perm); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

func writeAtomicRoot(root *os.Root, rel, value string, perm os.FileMode) error {
	dir := filepath.Dir(rel)
	base := filepath.Base(rel)
	tmpName := "." + base + "." + rand.Text()
	tmpRel := tmpName
	if dir != "." {
		tmpRel = dir + "/" + tmpName
	}
	f, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmpRel) }()
	n, err := io.WriteString(f, value)
	if closeErr := f.Close(); err != nil || closeErr != nil || n != len(value) {
		return ErrSecretFiles
	}
	return root.Rename(tmpRel, rel)
}

func ensureShmRoot(dir string) error {
	rel, ok := strings.CutPrefix(dir, policy.ShmPrefix)
	if !ok || rel == "" {
		return ErrSecretFiles
	}
	shmInfo, err := os.Lstat(policy.ShmDirectory)
	if err != nil || !shmInfo.IsDir() {
		return ErrSecretFiles
	}
	shmRoot, err := os.OpenRoot(policy.ShmDirectory)
	if err != nil {
		return ErrSecretFiles
	}
	defer func() { _ = shmRoot.Close() }()
	if !isTmpfsMount(shmRoot, shmInfo) {
		return ErrSecretFiles
	}
	return mkdirAllRoot(shmRoot, rel, 0o700)
}

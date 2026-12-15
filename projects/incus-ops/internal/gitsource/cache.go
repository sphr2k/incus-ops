package gitsource

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

const maxCacheBytes = 16 * manifest.MaxInputBytes

type cacheRecord struct {
	Binding   [32]byte
	Revision  string
	Ancestors []string
	Desired   json.RawMessage
}

func (cfg Config) cacheBinding() [32]byte {
	// Credentials are read for fetches only and never serialized.
	fields := []string{cfg.CacheOwner, cfg.URL, cfg.Ref, cfg.Path, cfg.AssetRoot, cfg.Project,
		strings.Join(cfg.ClusterMembers, "\n")}
	return sha256.Sum256([]byte(strings.Join(fields, "\x00")))
}

func (source *Source) loadCache() Snapshot {
	cfg := source.config
	info, err := os.Lstat(cfg.CachePath)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return Snapshot{}
	}
	file, err := os.Open(cfg.CachePath)
	if err != nil {
		return Snapshot{}
	}
	defer func() { _ = file.Close() }()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) || actual.Mode().Perm()&0o077 != 0 {
		return Snapshot{}
	}
	data, err := io.ReadAll(io.LimitReader(file, maxCacheBytes+1))
	var record cacheRecord
	if err != nil || len(data) > maxCacheBytes || json.Unmarshal(data, &record) != nil ||
		record.Binding != cfg.cacheBinding() || !objectID.MatchString(record.Revision) ||
		len(record.Ancestors) > maxPackObjects || !slices.IsSorted(record.Ancestors) ||
		!slices.Contains(record.Ancestors, record.Revision) {
		return Snapshot{}
	}
	if objectID.MatchString(cfg.Ref) && cfg.Ref != record.Revision {
		return Snapshot{}
	}
	snapshot := Snapshot{Revision: record.Revision, normalized: record.Desired, ancestors: record.Ancestors,
		clusterMembers: cfg.ClusterMembers}
	set, err := snapshot.Manifests()
	if err != nil || cfg.CheckSnapshot != nil && cfg.CheckSnapshot(set) != nil {
		return Snapshot{}
	}
	return snapshot
}

func (snapshot Snapshot) DescendsFrom(commit string) bool {
	_, found := slices.BinarySearch(snapshot.ancestors, commit)
	return commit == "" || snapshot.Revision == commit || found
}

func (snapshot Snapshot) IsRuntimeSnapshot() bool { return len(snapshot.normalized) != 0 }

func (source *Source) persist(snapshot Snapshot) error {
	record := cacheRecord{source.config.cacheBinding(), snapshot.Revision, snapshot.ancestors, snapshot.normalized}
	data, err := json.Marshal(record)
	if err != nil || len(data) > maxCacheBytes {
		return errors.New("git cache exceeds size limit")
	}
	return replaceCache(source.config.CachePath, data)
}

// replaceCache publishes a complete record by renaming a synced file in the
// same directory. A terminated writer can leave a temporary file, which readers
// never consider a snapshot.
func replaceCache(name string, data []byte) error {
	dir, err := os.Open(filepath.Dir(name))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	file, err := os.CreateTemp(dir.Name(), ".git-snapshot-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, writeErr := io.Copy(file, bytes.NewReader(data))
	var syncErr error
	if writeErr == nil {
		syncErr = file.Sync()
	}
	if err := errors.Join(writeErr, syncErr, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), name); err != nil {
		return err
	}
	return dir.Sync()
}

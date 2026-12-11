// Package gitsource fetches and validates Git revisions for reconciliation.
package gitsource

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

const defaultTimeout = 30 * time.Second

var objectID = regexp.MustCompile(`^[0-9a-f]{40}$`)

type Config struct {
	URL                 string
	Ref                 string
	Path                string
	AssetRoot           string
	Project             string
	ClusterMembers      []string
	TokenFile           string
	CAFile              string
	Timeout             time.Duration
	AllowNonFastForward bool
	// AcceptedRevision supplies the initial history anchor for Poll.
	AcceptedRevision string
}

// Snapshot holds an immutable, statically validated tree. The zero snapshot
// represents the absence of an accepted revision.
type Snapshot struct {
	Revision       string
	project        string
	clusterMembers []string
	assetRoot      string
	files          [][]byte
	assets         map[string]manifest.AssetEntry
}

// SnapshotFromFiles constructs a Snapshot from raw manifest files for testing.
func SnapshotFromFiles(revision, project string, files [][]byte) Snapshot {
	return Snapshot{Revision: revision, project: project, files: files}
}

// ClusterSnapshotFromFiles is SnapshotFromFiles validated against enrolled
// member names, for testing cluster admission.
func ClusterSnapshotFromFiles(revision, project string, members []string, files [][]byte) Snapshot {
	return Snapshot{Revision: revision, project: project, clusterMembers: members, files: files}
}

// Manifests returns an independent copy of the validated manifests with bound assets.
func (snapshot Snapshot) Manifests() (manifest.Set, error) {
	set, err := decodeFiles(snapshot.project, snapshot.clusterMembers, snapshot.files)
	if err != nil {
		return manifest.Set{}, err
	}
	if len(snapshot.assets) > 0 || len(set.ReferencedGitPaths()) > 0 {
		if err := set.BindAssets(snapshot.assetRoot, snapshot.assets); err != nil {
			return manifest.Set{}, err
		}
	}
	return set, nil
}

type Result struct {
	Snapshot        Snapshot
	FetchedRevision string
	CheckedAt       time.Time
	VerifiedAt      time.Time
	Fresh           bool
	Changed         bool
}

// Source serializes fetches and holds the last statically verified snapshot in memory.
type Source struct {
	gate         chan struct{}
	config       Config
	closed       bool
	snapshot     Snapshot
	verifiedAt   time.Time
	verifiedFrom string
}

func New(ctx context.Context, config Config) (*Source, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	if config.Timeout == 0 {
		config.Timeout = defaultTimeout
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	config.ClusterMembers = slices.Clone(config.ClusterMembers)
	return &Source{gate: make(chan struct{}, 1), config: config}, nil
}

func (config Config) validate() error {
	remote, err := url.Parse(config.URL)
	if err != nil || remote.Scheme != "https" || remote.Hostname() == "" || remote.Path == "" ||
		remote.User != nil || remote.RawQuery != "" || remote.ForceQuery ||
		strings.Contains(config.URL, "#") {
		return errors.New("source requires an HTTPS repository URL without credentials, query or fragment")
	}
	if !objectID.MatchString(config.Ref) {
		if !strings.HasPrefix(config.Ref, "refs/heads/") && !strings.HasPrefix(config.Ref, "refs/tags/") {
			return errors.New("source requires a full branch ref, tag ref or commit ID")
		}
		if plumbing.ReferenceName(config.Ref).Validate() != nil {
			return errors.New("invalid Git ref")
		}
	}
	if config.AcceptedRevision != "" && !objectID.MatchString(config.AcceptedRevision) {
		return errors.New("accepted revision must be a SHA-1 commit ID")
	}
	if !fs.ValidPath(config.Path) || strings.ContainsAny(config.Path, "\\:\x00\r\n") {
		return errors.New("source path must be a clean relative path or the repository root")
	}
	if !manifest.ValidAssetRoot(config.AssetRoot) {
		return errors.New("asset root must be a clean repo-relative prefix")
	}
	if config.Timeout < 0 {
		return errors.New("source timeout cannot be negative")
	}
	for _, file := range []string{config.TokenFile, config.CAFile} {
		if file != "" && !filepath.IsAbs(file) {
			return errors.New("source credential paths must be absolute")
		}
	}
	return nil
}

// Poll performs one bounded fetch. On failure it returns the last verified
// snapshot, if any, with Fresh=false. Cancellation while waiting for another
// poll returns the context error before accessing the source. Activation still
// requires the reconciler's capability and ownership checks.
func (source *Source) Poll(ctx context.Context) (Result, error) {
	return source.poll(ctx, nil)
}

// PollFromAccepted verifies ancestry against the caller's active commit.
// An empty commit means the caller has not accepted a revision yet.
func (source *Source) PollFromAccepted(ctx context.Context, accepted string) (Result, error) {
	if accepted != "" && !objectID.MatchString(accepted) {
		return Result{}, errors.New("accepted revision must be a SHA-1 commit ID")
	}
	return source.poll(ctx, &accepted)
}

func (source *Source) poll(ctx context.Context, accepted *string) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, source.config.Timeout)
	defer cancel()
	select {
	case source.gate <- struct{}{}:
		defer func() { <-source.gate }()
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	result := Result{Snapshot: source.snapshot, VerifiedAt: source.verifiedAt}
	previous := source.snapshot.Revision
	if previous == "" {
		previous = source.config.AcceptedRevision
	}
	if accepted != nil {
		previous = *accepted
	}
	if source.config.AllowNonFastForward {
		previous = ""
	}

	revision, files, assets, err := source.candidate(ctx, previous)
	result.CheckedAt = time.Now().UTC()
	result.FetchedRevision = revision
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if revision != source.snapshot.Revision {
		source.snapshot = Snapshot{
			Revision:       revision,
			project:        source.config.Project,
			clusterMembers: source.config.ClusterMembers,
			assetRoot:      source.config.AssetRoot,
			files:          files,
			assets:         assets,
		}
		result.Changed = true
	}

	source.verifiedAt = result.CheckedAt
	source.verifiedFrom = previous
	result.Snapshot = source.snapshot
	result.VerifiedAt = source.verifiedAt
	result.Fresh = true
	return result, nil
}

func (source *Source) candidate(ctx context.Context, previous string) (string, [][]byte, map[string]manifest.AssetEntry, error) {
	if source.closed {
		return "", nil, nil, errors.New("source is closed")
	}
	var verifiedRevision string
	if source.snapshot.Revision == previous || source.verifiedFrom == previous {
		verifiedRevision = source.snapshot.Revision
	}
	fetched, err := source.fetch(ctx, verifiedRevision)
	if err != nil {
		return "", nil, nil, err
	}
	revision := fetched.revision
	if revision == verifiedRevision {
		return revision, nil, nil, nil
	}
	ancestor, err := fetched.verifyHistory(ctx, previous)
	if err != nil {
		return revision, nil, nil, err
	}
	if !ancestor {
		return revision, nil, nil, errors.New("fetched revision does not descend from its history anchor")
	}

	inputs, err := fetched.readTree(ctx, source.config.Path)
	if err != nil {
		return revision, nil, nil, err
	}
	files, err := manifest.RenderSource(ctx, inputs)
	if err != nil {
		return revision, nil, nil, fmt.Errorf("invalid Git manifest snapshot: %w", err)
	}
	set, err := decodeFiles(source.config.Project, source.config.ClusterMembers, files)
	if err != nil {
		return revision, nil, nil, fmt.Errorf("invalid Git manifest snapshot: %w", err)
	}
	// The cache can reject a move early only when it is the exact predecessor.
	// A cold cache leaves authoritative transition checks to admission.
	if source.config.ClusterMembers != nil && previous != "" && source.snapshot.Revision == previous {
		prior, err := source.snapshot.Manifests()
		if err != nil {
			return revision, nil, nil, err
		}
		if err := manifest.CheckPlacementTransition(prior, set); err != nil {
			return revision, nil, nil, err
		}
	}
	paths := set.ReferencedGitPaths()
	var assets map[string]manifest.AssetEntry
	if len(paths) > 0 {
		assets, err = fetched.readAssets(ctx, source.config.AssetRoot, paths)
		if err != nil {
			return revision, nil, nil, fmt.Errorf("invalid Git configuration assets: %w", err)
		}
		if err := set.BindAssets(source.config.AssetRoot, assets); err != nil {
			return revision, nil, nil, fmt.Errorf("invalid Git configuration assets: %w", err)
		}
	}
	return revision, files, assets, nil
}

func (source *Source) Close() error {
	source.gate <- struct{}{}
	defer func() { <-source.gate }()
	source.closed = true
	return nil
}

func decodeFiles(project string, members []string, files [][]byte) (manifest.Set, error) {
	if members != nil {
		return manifest.DecodeClusterFiles(project, members, files)
	}
	return manifest.DecodeFiles(project, files)
}

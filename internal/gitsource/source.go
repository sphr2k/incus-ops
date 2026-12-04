// Package gitsource fetches and validates Git revisions for reconciliation.
package gitsource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"path/filepath"
	"regexp"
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
	Project             string
	TokenFile           string
	CAFile              string
	Timeout             time.Duration
	AllowNonFastForward bool
	// AcceptedRevision is the source-bound commit recovered from the journal.
	AcceptedRevision string
}

// Snapshot holds an immutable, statically validated tree. The zero snapshot
// represents the absence of an accepted revision.
type Snapshot struct {
	Revision string
	project  string
	files    [][]byte
}

// Manifests returns an independent copy of the validated manifests.
func (snapshot Snapshot) Manifests() (manifest.Set, error) {
	return decode(snapshot.project, snapshot.files)
}

type Result struct {
	Snapshot        Snapshot
	FetchedRevision string
	CheckedAt       time.Time
	VerifiedAt      time.Time
	Fresh           bool
	Changed         bool
}

// Source serializes fetches and holds the last accepted snapshot in memory.
type Source struct {
	gate       chan struct{}
	config     Config
	closed     bool
	snapshot   Snapshot
	verifiedAt time.Time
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
// poll returns the context error before accessing the source. Freshness here
// is about the Git source;
// activation still requires the reconciler's capability and ownership checks.
func (source *Source) Poll(ctx context.Context) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, source.config.Timeout)
	defer cancel()
	select {
	case source.gate <- struct{}{}:
		defer func() { <-source.gate }()
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	result := Result{Snapshot: source.snapshot, VerifiedAt: source.verifiedAt}

	revision, files, err := source.poll(ctx)
	result.CheckedAt = time.Now().UTC()
	result.FetchedRevision = revision
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if revision != source.snapshot.Revision {
		source.snapshot = Snapshot{Revision: revision, project: source.config.Project, files: files}
		result.Changed = true
	}

	source.verifiedAt = result.CheckedAt
	result.Snapshot = source.snapshot
	result.VerifiedAt = source.verifiedAt
	result.Fresh = true
	return result, nil
}

func (source *Source) poll(ctx context.Context) (string, [][]byte, error) {
	if source.closed {
		return "", nil, errors.New("source is closed")
	}
	fetched, err := source.fetch(ctx)
	if err != nil {
		return "", nil, err
	}
	revision := fetched.revision
	if revision == source.snapshot.Revision {
		return revision, nil, nil
	}
	previous := source.snapshot.Revision
	if previous == "" {
		previous = source.config.AcceptedRevision
	}
	if source.config.AllowNonFastForward {
		previous = ""
	}
	ancestor, err := fetched.verifyHistory(ctx, previous)
	if err != nil {
		return revision, nil, err
	}
	if !ancestor {
		return revision, nil, errors.New("fetched revision does not descend from the last verified revision")
	}

	files, err := fetched.readTree(ctx, source.config.Path)
	if err != nil {
		return revision, nil, err
	}
	if _, err := decode(source.config.Project, files); err != nil {
		return revision, nil, fmt.Errorf("invalid Git manifest snapshot: %w", err)
	}
	return revision, files, nil
}

func decode(project string, files [][]byte) (manifest.Set, error) {
	inputs := make([]io.Reader, 0, len(files))
	for _, data := range files {
		inputs = append(inputs, bytes.NewReader(data))
	}
	return manifest.Decode(project, inputs...)
}

func (source *Source) Close() error {
	source.gate <- struct{}{}
	defer func() { <-source.gate }()
	source.closed = true
	return nil
}

// Package bootstrap implements the initial native management handoff.
package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	ReadyFile     = "bootstrap-ready"
	HandoffFile   = "bootstrap-handoff"
	ProvidersFile = "bootstrap-providers.json"
)

var gitRevision = regexp.MustCompile(`^[a-f0-9]{40}$`)

func ValidateHandoff(dir, revision, identity string) error {
	if !filepath.IsAbs(dir) || !gitRevision.MatchString(revision) || !policy.ValidDigest(identity) {
		return errors.New("invalid bootstrap handoff configuration")
	}
	return nil
}

// PreparationRecorded protects a previously seeded journal from reset.
func PreparationRecorded(dir string) bool {
	for _, name := range []string{ReadyFile, HandoffFile} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

func AwaitHandoff(ctx context.Context, dir, revision, identity string, prepare func() error) error {
	if err := ValidateHandoff(dir, revision, identity); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return errors.New("cannot open the bootstrap handoff volume")
	}
	defer func() { _ = root.Close() }()

	matches := func() (bool, error) {
		data, err := policy.ReadFile(root, HandoffFile, 128)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil || string(data) != revision+"\n"+identity+"\n" {
			return false, errors.New("bootstrap handoff does not match the authorized revision and management configuration")
		}
		return true, nil
	}
	if ready, err := matches(); ready || err != nil {
		return err
	}
	if err := prepare(); err != nil {
		return err
	}
	if err := policy.WriteFile(root, ReadyFile, []byte(revision+"\n"+identity+"\n"), 0600); err != nil {
		return errors.New("cannot record reconciler readiness on the bootstrap volume")
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ready, err := matches(); ready || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

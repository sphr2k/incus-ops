package bootstrap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// CheckpointStore persists the bootstrap identity and authorization across
// process boundaries. Callers supplying a store must serialize Apply calls
// for the same target. Save must durably commit before returning success.
type CheckpointStore interface {
	// Load returns an error matching os.ErrNotExist for an unused checkpoint.
	Load(context.Context) ([]byte, error)
	Save(context.Context, []byte) error
}

const checkpointFile = "bootstrap.json"

type fileCheckpointStore struct {
	root *os.Root
}

func (s fileCheckpointStore) Load(context.Context) ([]byte, error) {
	return policy.ReadFile(s.root, checkpointFile, 1024)
}

func (s fileCheckpointStore) Save(_ context.Context, raw []byte) error {
	return policy.WriteFile(s.root, checkpointFile, raw, 0600)
}

func loadStoredCheckpoint(ctx context.Context, store CheckpointStore, binding, scope, revision string, preview bool) (checkpoint, error) {
	var state checkpoint
	raw, err := store.Load(ctx)
	if errors.Is(err, os.ErrNotExist) {
		state = checkpoint{Owner: uuid.New(), Epoch: uuid.New(), Binding: binding, Scope: scope, Revision: revision, PlanOnly: preview}
		return state, saveStoredCheckpoint(ctx, store, state)
	}
	if err != nil || policy.DecodeStrict(raw, &state) != nil || state.Owner == uuid.Nil || state.Epoch == uuid.Nil ||
		(state.PlanOnly && state.Authorized) {
		return checkpoint{}, errors.New("bootstrap checkpoint is invalid")
	}
	if state.Scope != scope {
		return checkpoint{}, errors.New("bootstrap checkpoint belongs to a different target or source")
	}
	if state.Binding != binding || state.Revision != revision {
		// Planning has reserved identities locally but has created no Incus
		// resources. A new review can supersede an earlier plan reservation.
		if preview && state.PlanOnly {
			state = checkpoint{Owner: uuid.New(), Epoch: uuid.New(), Binding: binding, Scope: scope, Revision: revision, PlanOnly: true}
			return state, saveStoredCheckpoint(ctx, store, state)
		}
		return checkpoint{}, errors.New("bootstrap checkpoint does not match the authorized target, source and revision")
	}
	return state, nil
}

func saveStoredCheckpoint(ctx context.Context, store CheckpointStore, state checkpoint) error {
	raw, err := json.Marshal(state)
	if err != nil || store.Save(ctx, raw) != nil {
		return errors.New("cannot persist the bootstrap checkpoint")
	}
	return nil
}

func checkpointScope(cfg Options, project string, pin []byte) string {
	value := sha256.Sum256([]byte(strings.Join([]string{
		cfg.Endpoint, string(pin), project, cfg.Git.URL, cfg.Git.Ref, cfg.Git.Path,
	}, "\x00")))
	return hex.EncodeToString(value[:])
}

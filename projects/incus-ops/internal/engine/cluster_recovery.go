package engine

import (
	"context"
	"errors"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// RecoverClusterJournal runs a recovery-only pass against an existing journal.
// The journal lock excludes a running writer. No Incus mutations are dispatched.
func RecoverClusterJournal(ctx context.Context, cfg Config, members []manifest.MemberEnrollment) (err error) {
	if cfg.Apply || cfg.InitializeJournal || cfg.Incus.ClusterMember != "" || cfg.JournalPath == "" {
		return reconcile.ErrGuard
	}
	client, err := incusapi.Connect(ctx, cfg.Incus)
	if err != nil {
		return err
	}
	defer client.Close()
	binding, err := clusterJournalBinding(ctx, client, cfg)
	if err != nil {
		return err
	}
	store, err := journal.OpenCluster(ctx, cfg.JournalPath, binding, members)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	return reconcile.RecoverPendingClusterCreates(ctx, client, store)
}

// clusterJournalBinding binds a multi-member journal to the cluster ID. The
// runtime migrates a journal still bound to the server key on its next start.
func clusterJournalBinding(ctx context.Context, client *incusapi.Client, cfg Config) (journal.Binding, error) {
	binding, err := journalBinding(cfg)
	if err != nil {
		return journal.Binding{}, err
	}
	if binding.Server, err = client.ClusterID(ctx); err != nil {
		return journal.Binding{}, err
	}
	return binding, nil
}

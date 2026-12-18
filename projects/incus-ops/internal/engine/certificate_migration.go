package engine

import (
	"context"
	"errors"
	"time"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/certs"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// seedInheritedCertificateRuns snapshots already-running workloads before
// the receipt-aware controllers can admit Git changes, start a workload or
// rotate a certificate. Future restarts do not regenerate this snapshot.
func seedInheritedCertificateRuns(ctx context.Context, source *sourceController, native *incusapi.Client, reader *certs.Manager) error {
	view, err := source.store.Readback(ctx)
	if err != nil || view.InheritedCertificates.Captured() {
		return err
	}
	legacy := journal.InheritedCertificateRuns{Runs: make(map[string]journal.CertificateRunEvidence)}
	if len(view.Snapshot) == 0 {
		return source.store.RecordInheritedCertificateRuns(ctx, view.Revision, legacy)
	}
	set, err := source.store.DecodeSnapshot(view.Snapshot)
	if err != nil {
		return err
	}
	// The accepted snapshot predates the management handoff. Its old
	// management identity is expected here and confers no write authority.
	historical, err := source.compileGraph(set)
	// Like source restore, the migration can continue with an incompatible
	// retained graph. Only this historical snapshot can grant inherited evidence.
	if err != nil || len(historical.certificates) == 0 {
		return source.store.RecordInheritedCertificateRuns(ctx, view.Revision, legacy)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	instances, err := native.ListInstances(ctx)
	if err != nil {
		return err
	}
	byName := make(map[string]*api.Instance, len(instances))
	for i := range instances {
		byName[instances[i].Name] = &instances[i]
	}
	type issuance struct {
		generation string
		storedAt   time.Time
	}
	generations := make(map[string]issuance)
	for _, entry := range view.Entries {
		n := historical.nodes[nativeID(entry.Key)]
		instance := byName[entry.Key.Name]
		if entry.CertificateApplication != nil || len(n.certificates) == 0 || n.instance.Spec.PowerState != "Running" ||
			!currentBoundRun(n, entry, instance) || instance.LastUsedAt.IsZero() {
			continue
		}
		run := journal.CertificateRunEvidence{
			Launch: *entry.Launch, NativeUUID: entry.Applied.NativeUUID, StartedAt: instance.LastUsedAt,
			Generations: policy.CertificateGenerations{Restart: map[string]string{}, Live: map[string]string{}},
		}
		for _, use := range n.certificates {
			stored, checked := generations[use.name]
			if !checked {
				generation, storedAt, err := reader.StoredGeneration(ctx, use.name)
				if err == nil {
					stored = issuance{generation: generation, storedAt: storedAt}
				} else if !errors.Is(err, certs.ErrNotExported) {
					return err
				}
				generations[use.name] = stored
			}
			if stored.generation == "" || !stored.storedAt.Before(run.StartedAt) {
				continue
			}
			if use.scope == policy.ActivationLive {
				run.Generations.Live[use.name] = stored.generation
			} else {
				run.Generations.Restart[use.name] = stored.generation
			}
		}
		if len(run.Generations.Restart)+len(run.Generations.Live) != 0 {
			legacy.Runs[entry.Launch.BindingID] = run
		}
	}
	return source.store.RecordInheritedCertificateRuns(ctx, view.Revision, legacy)
}

func currentBoundRun(n node, entry journal.Entry, instance *api.Instance) bool {
	return instance != nil && instance.StatusCode == api.Running && (n.member.Name == "" || n.member.Name == instance.Location) &&
		entry.Launch != nil && markerMatches(instance.Config, entry) &&
		entry.Applied.NativeUUID != "" && entry.Applied.NativeUUID == instance.Config["volatile.uuid"]
}

func inheritedGenerations(legacy *journal.InheritedCertificateRuns, n node, entry journal.Entry, instance *api.Instance) policy.CertificateGenerations {
	if legacy == nil || !currentBoundRun(n, entry, instance) {
		return policy.CertificateGenerations{}
	}
	run, found := legacy.Runs[entry.Launch.BindingID]
	if !found || !matchesCertificateRun(run, entry, instance) {
		return policy.CertificateGenerations{}
	}
	return run.Generations
}

func matchesCertificateRun(run journal.CertificateRunEvidence, entry journal.Entry, instance *api.Instance) bool {
	return run.Launch == *entry.Launch && run.NativeUUID == entry.Applied.NativeUUID &&
		!run.StartedAt.IsZero() && run.StartedAt.Equal(instance.LastUsedAt)
}

func (q *workQueue) retainCertificateApplication(ctx context.Context, native *incusapi.Writer, n node,
	source journal.Revision, publication policy.Revision, result policy.RefreshResult,
) error {
	if result.StartupConfirmedAt.IsZero() || len(result.AppliedCertificates.Restart)+len(result.AppliedCertificates.Live) == 0 {
		return nil
	}
	if native == nil {
		return &bindingError{
			reason:   "secret_binding_pending",
			detail:   formatBindingContext(n, n.memberID(), "native writer unavailable to record certificate application"),
			nextStep: "Wait for the native Incus writer to become available.",
		}
	}
	entry, err := q.store.Get(ctx, n.key)
	if err != nil {
		return err
	}
	instance, _, err := native.GetInstance(ctx, n.key.Name)
	if err != nil {
		return err
	}
	if !currentBoundRun(n, entry, instance) || !receiptMatchesStart(instance, result.StartupConfirmedAt) {
		return nil
	}
	run := journal.CertificateRunEvidence{Launch: *entry.Launch, NativeUUID: entry.Applied.NativeUUID,
		StartedAt: instance.LastUsedAt, Generations: result.AppliedCertificates}
	return q.store.RecordCertificateApplication(ctx, n.key, source, publication, run)
}

func receiptMatchesStart(instance *api.Instance, confirmedAt time.Time) bool {
	return !instance.LastUsedAt.IsZero() && !confirmedAt.Before(instance.LastUsedAt)
}

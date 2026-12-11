package engine

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/sphr2k/incus-ops/internal/controlapi"
	"github.com/sphr2k/incus-ops/internal/deploymentstatus"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/management"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

const (
	controlAPIInterval = 5 * time.Second
	controlAPIRetry    = 30 * time.Second
)

// controlBackend exposes the reconciler's existing read model, journal and
// source trigger to the control API. It reads; it never plans or applies.
type controlBackend struct{ r *Runtime }

func (b controlBackend) Status() (deploymentstatus.Deployment, bool) {
	if b.r.status == nil {
		return deploymentstatus.Deployment{}, false
	}
	return b.r.status.Latest()
}

func (b controlBackend) VerifyNative(ctx context.Context, status deploymentstatus.Deployment, revision, digest string) deploymentstatus.Condition {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return management.VerifyNativeStatus(ctx, b.r.client, status, revision, digest)
}

func (b controlBackend) Journal(ctx context.Context) ([]controlapi.JournalRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	entries, err := b.r.store.List(ctx)
	if err != nil {
		return nil, err
	}
	return journalRecords(entries), nil
}

func (b controlBackend) Trigger(ctx context.Context, wait bool) (controlapi.TriggerResult, error) {
	if b.r.trigger == nil {
		return controlapi.TriggerResult{}, errors.New("source trigger is unavailable")
	}
	return b.r.trigger.Trigger(ctx, wait)
}

// journalRecords projects journal entries without markers, digests, native
// UUIDs or launch material. Pending operations come first.
func journalRecords(entries []journal.Entry) []controlapi.JournalRecord {
	var pending, history []controlapi.JournalRecord
	for _, entry := range entries {
		base := controlapi.JournalRecord{Kind: string(entry.Key.Kind), Name: entry.Key.Name,
			Project: entry.Key.Project, Pool: entry.Key.Pool, Member: entry.Key.Member}
		if entry.Pending != nil {
			record := base
			record.State = controlapi.JournalPending
			record.Action, record.Phase = string(entry.Pending.Action), string(entry.Pending.Phase)
			record.Revision = entry.Pending.Revision.Commit
			pending = append(pending, record)
		}
		if entry.Applied != nil {
			record := base
			record.State = controlapi.JournalApplied
			record.Revision, record.Retained = entry.Applied.Revision.Commit, entry.Applied.Retained
			history = append(history, record)
		}
		for _, retired := range entry.RetiredIntents {
			record := base
			record.State = controlapi.JournalRetired
			record.Action, record.Phase = string(retired.Action), string(retired.Phase)
			record.Revision, record.SettledRevision = retired.Revision.Commit, retired.SettledAt.Commit
			history = append(history, record)
		}
	}
	return append(pending, history...)
}

// lockedWriter serializes the runtime's sanitized event output.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// serveControlAPI applies the accepted revision's control API declaration.
// Listener failures are reported as events and retried; they never stop the
// runtime.
func (r *Runtime) serveControlAPI(ctx context.Context, audit func(map[string]any)) {
	service := controlapi.NewService(controlBackend{r: r}, r.events, audit)
	listener := controlapi.NewListener(service, r.controlStateDir, "", audit)
	defer listener.Close()
	ticker := time.NewTicker(controlAPIInterval)
	defer ticker.Stop()
	var failedAt time.Time
	for {
		var spec *manifest.ControlAPISpec
		if active, err := readSource(ctx, r.st); err == nil && active.graph != nil && active.graph.incusOps != nil {
			spec = active.graph.incusOps.Spec.ControlAPI
		}
		if !listener.Pending(spec) || time.Since(failedAt) >= controlAPIRetry {
			if err := listener.Apply(spec); err != nil {
				failedAt = time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

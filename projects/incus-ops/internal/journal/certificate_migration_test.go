package journal

import (
	"testing"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestInheritedCertificateRunsAreCapturedOnce(t *testing.T) {
	ctx := t.Context()
	store, path, revision := newJournal(t)
	initial := InheritedCertificateRuns{Runs: map[string]InheritedCertificateRun{
		"existing": {Generations: policy.CertificateGenerations{Restart: map[string]string{"edge": "original"}}},
	}}
	if err := store.RecordInheritedCertificateRuns(ctx, revision, initial); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.RecordInheritedCertificateRuns(ctx, revision, InheritedCertificateRuns{}); err != nil {
		t.Fatal(err)
	}
	first, err := store.Readback(ctx)
	if err != nil || first.InheritedCertificates == nil {
		t.Fatalf("read inherited certificate runs: %+v, %v", first.InheritedCertificates, err)
	}
	first.InheritedCertificates.Runs["existing"].Generations.Restart["edge"] = "modified"
	next, err := store.Readback(ctx)
	if err != nil || next.InheritedCertificates == nil ||
		next.InheritedCertificates.Runs["existing"].Generations.Restart["edge"] != "original" {
		t.Fatalf("inherited certificate runs were replaced: %+v, %v", next.InheritedCertificates, err)
	}
}

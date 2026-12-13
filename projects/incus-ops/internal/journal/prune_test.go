package journal

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func pruneSnapshot(t *testing.T, include, enabled bool) manifest.Set {
	t.Helper()
	root := "../../examples/monitoring/gitops"
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var inputs []io.Reader
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		raw := string(data)
		if entry.Name() == "management.yaml" {
			raw = strings.Replace(raw, manifest.Version, manifest.LifecycleVersion, 1)
			if !enabled {
				raw = strings.Replace(raw, "spec:\n", "spec:\n  prune: false\n", 1)
			}
		}
		inputs = append(inputs, strings.NewReader(raw))
	}
	if include {
		inputs = append(inputs, strings.NewReader(`{
apiVersion: "incus-ops.io/v1alpha3", kind: "Instance", metadata: {name: "prune-fixture"},
spec: {incus: {type: "container", source: {type: "image", protocol: "oci", server: "https://registry.example", alias: "example/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}
}`))
	}
	set, err := manifest.Decode("", inputs...)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestPruneIntentSurvivesPauseAndFencesUUID(t *testing.T) {
	j, path, initial := newJournal(t)
	ctx := t.Context()
	set := pruneSnapshot(t, true, true)
	active, err := j.ActivateDesiredSnapshot(ctx, initial, initial.Commit, set, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: set.ProjectName(), Name: "prune-fixture"}
	create := request(active, Create)
	create.Key, create.Lifecycle = key, Disposable
	intent := prepare(t, j, create)
	call := func(context.Context, Intent) (uuid.UUID, error) { return operationID, nil }
	if err := j.Submit(ctx, key, intent.ID, call); err != nil {
		t.Fatal(err)
	}
	native := uuid.NewString()
	if err := j.VerifyNative(ctx, key, intent.ID, intent.Marker, intent.Postcondition, native); err != nil {
		t.Fatal(err)
	}
	if err := j.Commit(ctx, key, intent.ID); err != nil {
		t.Fatal(err)
	}
	paused, err := j.ActivateDesiredSnapshot(ctx, active, revisionTwo, pruneSnapshot(t, false, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := j.PruneTarget(ctx, paused, key); found || err != nil {
		t.Fatalf("paused prune target: %t, %v", found, err)
	}
	invalid := pruneSnapshot(t, false, true)
	invalid.Inclusion.Invalid = []manifest.Identity{key}
	paused, err = j.ActivateIncludedSnapshot(ctx, paused, strings.Repeat("c", 40), invalid, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := j.PruneTarget(ctx, paused, key); found || err != nil {
		t.Fatalf("invalid declaration exposed a prune target: %t, %v", found, err)
	}
	unknown := pruneSnapshot(t, false, true)
	unknown.Inclusion.Unknown = true
	paused, err = j.ActivateIncludedSnapshot(ctx, paused, strings.Repeat("d", 40), unknown, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := j.PruneTarget(ctx, paused, key); found || err != nil {
		t.Fatalf("unknown identity exposed a prune target: %t, %v", found, err)
	}
	active, err = j.ActivateIncludedSnapshot(ctx, paused, strings.Repeat("e", 40), pruneSnapshot(t, false, true), nil)
	if err != nil {
		t.Fatal(err)
	}
	target, found, err := j.PruneTarget(ctx, active, key)
	if !found || err != nil || target.NativeUUID != native || target.Resource != intent.Marker.Resource {
		t.Fatalf("target changed across paused revisions: %+v, %v", target, err)
	}
	remove := request(active, Delete)
	remove.Key, remove.Lifecycle = key, Disposable
	remove.Live = Live{Present: true, Marker: intent.Marker, NativeUUID: uuid.NewString(), Fingerprint: Hash([]byte("etag"))}
	if _, err := j.Prepare(ctx, remove); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("prepared delete for different native UUID: %v", err)
	}
	remove.Live.NativeUUID = native
	deleting := prepare(t, j, remove)
	if err := j.Submit(ctx, key, deleting.ID, call); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path, testBinding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	entry, err := reopened.Get(ctx, key)
	if err != nil || entry.Pending == nil || entry.Pending.NativeUUID != native || entry.Pending.Operation != operationID {
		t.Fatalf("delete intent lost after reopen: %+v, %v", entry, err)
	}
	if err := reopened.CommitPruned(ctx, key, deleting.ID); err != nil {
		t.Fatal(err)
	}
	entry, err = reopened.Get(ctx, key)
	if err != nil || entry.Pending != nil || entry.Applied != nil {
		t.Fatalf("delete commit did not release ownership: %+v, %v", entry, err)
	}
}

func TestDeletePolicyRequiresVerifiedApplicationOnExistingIncarnation(t *testing.T) {
	j, _, rev := newJournal(t)
	ctx := t.Context()
	set := pruneSnapshot(t, true, true)
	instance := &set.Instances[len(set.Instances)-1]
	instance.Spec.DeletionPolicy = "Retain"
	var err error
	rev, err = j.ActivateDesiredSnapshot(ctx, rev, rev.Commit, set, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := instanceKey(*instance)
	native := uuid.NewString()
	apply := func(req Request) Intent {
		t.Helper()
		intent := prepare(t, j, req)
		if err := j.Submit(ctx, key, intent.ID, func(context.Context, Intent) (uuid.UUID, error) {
			return operationID, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := j.VerifyNative(ctx, key, intent.ID, intent.Marker, intent.Postcondition, native); err != nil {
			t.Fatal(err)
		}
		if err := j.Commit(ctx, key, intent.ID); err != nil {
			t.Fatal(err)
		}
		return intent
	}
	create := request(rev, Create)
	create.Key, create.Lifecycle = key, Disposable
	created := apply(create)

	// A generic verified native update does not apply the current Git policy.
	rev, err = j.ActivateDesiredSnapshot(ctx, rev, revisionTwo, pruneSnapshot(t, true, true), nil)
	if err != nil {
		t.Fatal(err)
	}
	update := request(rev, Update)
	update.Key, update.Lifecycle = key, Disposable
	update.Live = Live{Present: true, Marker: created.Marker, NativeUUID: native, Fingerprint: Hash([]byte("etag"))}
	updated := apply(update)
	entry, err := j.Get(ctx, key)
	if err != nil || entry.Applied == nil || entry.Applied.DeletionPolicy != "Retain" {
		t.Fatalf("unrelated update conferred Delete: %+v, %v", entry.Applied, err)
	}

	// Simulate older on-disk state with a predecessor-based target and no
	// effective policy. The legacy target cannot grant Delete during upgrade.
	if err := j.editEntry(ctx, key, func(entry *Entry) error {
		entry.Applied.DeletionPolicy = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rev, err = j.ActivateIncludedSnapshot(ctx, rev, strings.Repeat("c", 40), pruneSnapshot(t, false, true), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.modify(ctx, newDocument(headerID, document{}), func(doc *document) error {
		doc.Header.PruneEnabled = true
		doc.Header.PruneTargets = []PruneTarget{{Key: key, Resource: updated.Marker.Resource, NativeUUID: native}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := j.PruneTarget(ctx, rev, key); found || err != nil {
		t.Fatalf("legacy target conferred Delete: %t, %v", found, err)
	}
}

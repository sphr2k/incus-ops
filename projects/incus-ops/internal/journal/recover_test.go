package journal

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

func TestRecoverAppliedSeedsOriginalResourceID(t *testing.T) {
	ctx := t.Context()
	binding := Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	j, err := Initialize(ctx, filepath.Join(t.TempDir(), "journal"), binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	rev, err := j.Activate(ctx, Revision{}, strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	resource := uuid.New()
	desired := Hash([]byte("desired"))
	live := Live{
		Present: true, NativeUUID: uuid.New().String(), Fingerprint: Hash([]byte("etag")),
		Marker: Marker{Controller: binding.Controller, Source: binding.Source, Resource: resource, Desired: desired},
	}
	fields := []ownership.Field{{Kind: ownership.Config, Name: "limits.cpu"}}
	post := Hash([]byte("live"))
	if err := j.RecoverApplied(ctx, testKey, rev, live, fields, post, "", Persistent); err != nil {
		t.Fatal(err)
	}
	entry, err := j.Get(ctx, testKey)
	if err != nil || entry.Pending != nil || entry.Applied == nil ||
		entry.Applied.Marker.Resource != resource || entry.Applied.Marker.Desired != desired ||
		entry.Applied.Postcondition != post || len(entry.Applied.OwnedFields) != 1 {
		t.Fatalf("recovered ownership missing: %+v, %v", entry, err)
	}
	if err := j.RecoverApplied(ctx, testKey, rev, live, fields, post, "", Persistent); err != nil {
		t.Fatalf("idempotent recover failed: %v", err)
	}
	foreign := live
	foreign.Marker.Resource = uuid.New()
	if err := j.RecoverApplied(ctx, testKey, rev, foreign, fields, post, "", Persistent); !errors.Is(err, ErrOwnership) {
		t.Fatalf("conflicting recover returned %v", err)
	}
}

func TestRecoverAppliedRejectsUnmarkedOrPending(t *testing.T) {
	ctx := t.Context()
	binding := Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	j, err := Initialize(ctx, filepath.Join(t.TempDir(), "journal"), binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	rev, err := j.Activate(ctx, Revision{}, strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	live := Live{Present: true, Fingerprint: Hash([]byte("etag"))}
	if err := j.RecoverApplied(ctx, testKey, rev, live, nil, Hash([]byte("post")), "", Persistent); !errors.Is(err, ErrOwnership) {
		t.Fatalf("unmarked recover returned %v", err)
	}
	intent, err := j.Prepare(ctx, request(rev, Create))
	if err != nil {
		t.Fatal(err)
	}
	marked := Live{
		Present: true, Fingerprint: Hash([]byte("etag")),
		Marker: Marker{Controller: binding.Controller, Source: binding.Source, Resource: uuid.New(), Desired: Hash([]byte("desired"))},
	}
	if err := j.RecoverApplied(ctx, testKey, rev, marked, nil, Hash([]byte("post")), "", Persistent); !errors.Is(err, ErrPending) {
		t.Fatalf("pending recover returned %v", err)
	}
	if err := j.AbandonPrepared(ctx, testKey, intent.ID); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverAppliedPreservesVolumeMember(t *testing.T) {
	ctx := t.Context()
	binding := Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	j, err := Initialize(ctx, filepath.Join(t.TempDir(), "journal"), binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	rev, err := j.Activate(ctx, Revision{}, strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: testKey.Project, Pool: "local", Name: "data"}
	resource := uuid.New()
	live := Live{
		Present: true, Fingerprint: Hash([]byte("etag")),
		Marker: Marker{Controller: binding.Controller, Source: binding.Source, Resource: resource, Desired: Hash([]byte("vol"))},
	}
	if err := j.RecoverApplied(ctx, key, rev, live, nil, Hash([]byte("post")), "", Persistent); err != nil {
		t.Fatal(err)
	}
	entry, err := j.Get(ctx, key)
	if err != nil || entry.Applied == nil || entry.Applied.Marker.Resource != resource {
		t.Fatalf("volume recover failed: %+v, %v", entry, err)
	}
}

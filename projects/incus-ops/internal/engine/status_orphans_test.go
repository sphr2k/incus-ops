package engine

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
)

type orphanInventoryFixture struct {
	instance    *api.Instance
	instanceErr error
	volume      *api.StorageVolume
	volumeErr   error
	idle        bool
}

func (f orphanInventoryFixture) GetInstance(context.Context, string) (*api.Instance, string, error) {
	return f.instance, "", f.instanceErr
}

func (f orphanInventoryFixture) ProveProjectInstanceIdentityAbsent(context.Context, string, string, string) bool {
	return f.instance == nil && api.StatusErrorCheck(f.instanceErr, http.StatusNotFound)
}

func (f orphanInventoryFixture) GetCustomVolume(context.Context, string, string) (*api.StorageVolume, string, error) {
	return f.volume, "", f.volumeErr
}

func (f orphanInventoryFixture) NoActiveProjectOperations(context.Context) bool {
	return f.idle
}

func TestOrphanAbsenceRequiresNativeEvidence(t *testing.T) {
	missing := api.StatusErrorf(http.StatusNotFound, "fixture")
	forbidden := api.StatusErrorf(http.StatusForbidden, "fixture")
	for _, tc := range []struct {
		name   string
		mutate func(*orphanEvidence, *journal.Entry, *orphanInventoryFixture)
		want   bool
	}{
		{"idle project", func(_ *orphanEvidence, _ *journal.Entry, _ *orphanInventoryFixture) {}, true},
		{"active operations", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) { f.idle = false }, false},
		{"instance read forbidden", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) {
			f.instanceErr = forbidden
		}, false},
		{"live instance", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) {
			f.instanceErr = nil
			f.instance = &api.Instance{}
		}, false},
		{"current revision", func(e *orphanEvidence, j *journal.Entry, _ *orphanInventoryFixture) {
			j.Applied.Revision = e.source.Revision
		}, false},
		{"accepted instance", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			e.source.graph.nodes[nativeID(j.Key)] = node{}
		}, false},
		{"required by active resource", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			e.source.graph.nodes["dependency-fixture"] = node{requires: []observer.Key{observation(j.Key)}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := journal.Entry{Key: manifest.Identity{Kind: manifest.InstanceKind, Project: "example", Name: "old"},
				Applied: &journal.Applied{Revision: journal.Revision{Commit: strings.Repeat("a", 40), Generation: 1}}}
			evidence := orphanEvidence{ctx: t.Context(), project: "example", source: sourceSpec{Fresh: true,
				Revision: journal.Revision{Commit: strings.Repeat("b", 40), Generation: 2}, graph: &graph{nodes: map[resource.ID]node{}}}}
			fixture := orphanInventoryFixture{instanceErr: missing, idle: true}
			tc.mutate(&evidence, &entry, &fixture)
			evidence.native = fixture
			if got := evidence.absent(entry); got != tc.want {
				t.Fatalf("orphan absence = %t; want %t", got, tc.want)
			}
		})
	}
}

func TestOrphanVolumeAbsenceRequiresNativeEvidence(t *testing.T) {
	missing := api.StatusErrorf(http.StatusNotFound, "fixture")
	forbidden := api.StatusErrorf(http.StatusForbidden, "fixture")
	for _, tc := range []struct {
		name   string
		mutate func(*orphanEvidence, *journal.Entry, *orphanInventoryFixture)
		want   bool
	}{
		{"missing volume", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) { f.volumeErr = missing }, true},
		{"live volume", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) {
			f.volume = &api.StorageVolume{}
		}, false},
		{"volume read forbidden", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) { f.volumeErr = forbidden }, false},
		{"empty pool", func(_ *orphanEvidence, e *journal.Entry, f *orphanInventoryFixture) {
			e.Key.Pool = ""
			f.volumeErr = missing
		}, false},
		{"accepted volume", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			e.source.graph.nodes[nativeID(j.Key)] = node{}
			f.volumeErr = missing
		}, false},
		{"required by active instance", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			e.source.graph.nodes["dependency-fixture"] = node{requires: []observer.Key{observation(j.Key)}}
			f.volumeErr = missing
		}, false},
		{"same name required on another member", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			j.Key.Member = "old-member"
			moved := j.Key
			moved.Member = "new-member"
			e.source.graph.nodes["dependency-fixture"] = node{requires: []observer.Key{observation(moved)}}
			f.volumeErr = missing
		}, true},
		{"required on its own member", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			j.Key.Member = "old-member"
			e.source.graph.nodes["dependency-fixture"] = node{requires: []observer.Key{observation(j.Key)}}
			f.volumeErr = missing
		}, false},
		{"management volume", func(_ *orphanEvidence, e *journal.Entry, f *orphanInventoryFixture) {
			e.Key.Name = "ops-certs"
			f.volumeErr = missing
		}, false},
		{"current revision", func(e *orphanEvidence, j *journal.Entry, f *orphanInventoryFixture) {
			j.Applied.Revision = e.source.Revision
			f.volumeErr = missing
		}, false},
		{"active operations", func(_ *orphanEvidence, _ *journal.Entry, f *orphanInventoryFixture) {
			f.idle = false
			f.volumeErr = missing
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := journal.Entry{Key: manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "example", Pool: "local", Name: "old"},
				Applied: &journal.Applied{Revision: journal.Revision{Commit: strings.Repeat("a", 40), Generation: 1}}}
			evidence := orphanEvidence{ctx: t.Context(), project: "example", source: sourceSpec{Fresh: true,
				Revision: journal.Revision{Commit: strings.Repeat("b", 40), Generation: 2}, graph: &graph{nodes: map[resource.ID]node{}}}}
			fixture := orphanInventoryFixture{idle: true}
			tc.mutate(&evidence, &entry, &fixture)
			evidence.native = fixture
			if got := evidence.absent(entry); got != tc.want {
				t.Fatalf("volume orphan absence = %t; want %t", got, tc.want)
			}
		})
	}
}

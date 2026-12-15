package engine

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cosi "github.com/cosi-project/runtime/pkg/controller/runtime"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestPerKeyLockingPreventsConcurrentWritesToSameIdentity(t *testing.T) {
	var locker keyLocker
	var activeSame atomic.Int32
	var maxSame atomic.Int32

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := locker.Lock("StorageVolume/test/local/data")
			defer unlock()
			cur := activeSame.Add(1)
			for {
				prev := maxSame.Load()
				if cur <= prev || maxSame.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			activeSame.Add(-1)
		}()
	}
	wg.Wait()
	if maxSame.Load() != 1 {
		t.Fatalf("same-key lock permitted %d concurrent writers", maxSame.Load())
	}

	// Distinct keys must be able to proceed concurrently without blocking each other.
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	for _, id := range []resource.ID{"StorageVolume/test/local/a", "StorageVolume/test/local/b"} {
		wg.Add(1)
		go func(key resource.ID) {
			defer wg.Done()
			unlock := locker.Lock(key)
			defer unlock()
			entered <- struct{}{}
			<-release
		}(id)
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("distinct keys blocked each other")
		}
	}
	close(release)
	wg.Wait()
}

func TestStalledSlowImportAllowsBoundedIndependentProgress(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	watching := make(chan struct{})
	st := sourceWatchState{State: state.WrapCore(inmem.NewState()), watching: watching}
	loop, err := cosi.NewRuntime(st, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "journal")
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	store, err := journal.Initialize(ctx, file, binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	rev := journal.Revision{Commit: strings.Repeat("a", 40), Generation: 1}
	slow1Key := manifest.Identity{Kind: manifest.InstanceKind, Project: "test", Name: "vm-slow-1"}
	slow2Key := manifest.Identity{Kind: manifest.InstanceKind, Project: "test", Name: "vm-slow-2"}
	vol1Key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "test", Pool: "local", Name: "vol-fast-1"}
	vol2Key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "test", Pool: "local", Name: "vol-fast-2"}

	diskImg := &manifest.ImageSpec{Architecture: "x86_64"}
	g := &graph{
		nodes: map[resource.ID]node{
			nativeID(slow1Key): {key: slow1Key, instance: &manifest.Instance{Metadata: manifest.Metadata{Name: slow1Key.Name, Project: "test"}}, diskImage: diskImg},
			nativeID(slow2Key): {key: slow2Key, instance: &manifest.Instance{Metadata: manifest.Metadata{Name: slow2Key.Name, Project: "test"}}, diskImage: diskImg},
			nativeID(vol1Key):  {key: vol1Key, volume: &manifest.StorageVolume{Metadata: manifest.Metadata{Name: vol1Key.Name, Project: "test"}, Spec: manifest.StorageVolumeSpec{Pool: "local"}}},
			nativeID(vol2Key):  {key: vol2Key, volume: &manifest.StorageVolume{Metadata: manifest.Metadata{Name: vol2Key.Name, Project: "test"}, Spec: manifest.StorageVolumeSpec{Pool: "local"}}},
		},
		routes: map[eventKey][]resource.ID{},
	}

	stalledEntered := make(chan resource.ID, 2)
	releaseStalled := make(chan struct{})
	var slowInFlight atomic.Int32
	var maxSlowInFlight atomic.Int32
	var firstSlow sync.Once

	q := &workQueue{
		st:                  st,
		store:               store,
		apply:               true,
		project:             "test",
		ordinaryConcurrency: 2,
		slowConcurrency:     1,
		handlers: map[targetKind]nativeHandler{
			targetNode: func(ctx context.Context, target reconcileTarget, active sourceSpec) handlerResult {
				if target.node.diskImage != nil {
					cur := slowInFlight.Add(1)
					for {
						prev := maxSlowInFlight.Load()
						if cur <= prev || maxSlowInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					defer slowInFlight.Add(-1)
					firstSlow.Do(func() { stalledEntered <- target.id })
					select {
					case <-releaseStalled:
					case <-ctx.Done():
						return handlerResult{status: actionStatus{Revision: active.Revision}, attempted: true, err: ctx.Err()}
					}
				}
				return handlerResult{
					status:    actionStatus{Revision: active.Revision, Ready: true},
					attempted: true,
				}
			},
		},
	}

	if err := loop.RegisterQController(q); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- loop.Run(ctx) }()
	defer func() {
		cancel()
		if runErr := <-done; runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Errorf("runtime error: %v", runErr)
		}
	}()

	select {
	case <-watching:
	case <-ctx.Done():
		t.Fatal("ResourceReconciler did not subscribe to sourceType")
	}

	// Publish active snapshot containing 2 slow disk imports + 2 fast ordinary volumes.
	active := sourceSpec{Revision: rev, Fresh: true, graph: g}
	if err := st.Create(ctx, typed.NewResource[sourceSpec, sourceExtension](metadata(sourceType, sourceID), active)); err != nil {
		t.Fatal(err)
	}

	// Wait until one slow import enters and stalls.
	select {
	case <-stalledEntered:
	case <-ctx.Done():
		t.Fatal("slow import never started")
	}

	// Both ordinary volumes must reach Ready=true while the slow import is still stalled.
	waitReady := func(id resource.ID) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			item, err := st.Get(ctx, metadata(statusType, id))
			if err == nil && item.(*statusResource).TypedSpec().Ready {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("resource %s did not reach Ready while slow import was stalled", id)
	}
	waitReady(nativeID(vol1Key))
	waitReady(nativeID(vol2Key))

	if maxSlowInFlight.Load() > 1 {
		t.Fatalf("slow import capacity exceeded bound: max in-flight = %d, want <= 1", maxSlowInFlight.Load())
	}

	// Release stalled import and verify both slow imports eventually complete.
	close(releaseStalled)
	waitReady(nativeID(slow1Key))
	waitReady(nativeID(slow2Key))
}

func TestClassifyTargetRoutesAllResourceKinds(t *testing.T) {
	volKey := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "test", Pool: "local", Name: "data"}
	retiredKey := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "test", Pool: "local", Name: "old"}
	active := sourceSpec{
		graph: &graph{
			nodes: map[resource.ID]node{
				nativeID(volKey): {key: volKey},
			},
		},
	}
	cases := []struct {
		id   resource.ID
		want targetKind
	}{
		{fileProjectionGC, targetFileCollection},
		{nativeID(volKey), targetNode},
		{nativeID(retiredKey), targetRetired},
	}
	for _, tc := range cases {
		if got := classifyTarget(tc.id, active).kind; got != tc.want {
			t.Fatalf("classifyTarget(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}

type sourceWatchState struct {
	state.State
	watching chan struct{}
}

func (s sourceWatchState) WatchKindAggregated(ctx context.Context, kind resource.Kind, updates chan<- []state.Event, options ...state.WatchKindOption) error {
	err := s.State.WatchKindAggregated(ctx, kind, updates, options...)
	if err == nil && kind.Type() == sourceType {
		select {
		case <-s.watching:
		default:
			close(s.watching)
		}
	}
	return err
}

func TestExistingObservedDiskInstanceBypassesSlowSlot(t *testing.T) {
	ctx := t.Context()
	st := state.WrapCore(inmem.NewState())
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "test", Name: "vm-existing"}
	obs := resource.NewTombstone(observation(key).Pointer())
	if err := st.Create(ctx, obs); err != nil {
		t.Fatal(err)
	}
	target := reconcileTarget{
		kind: targetNode,
		id:   nativeID(key),
		node: node{
			key:       key,
			instance:  &manifest.Instance{Metadata: manifest.Metadata{Name: key.Name, Project: "test"}},
			diskImage: &manifest.ImageSpec{Architecture: "x86_64"},
		},
	}
	// Observed existing disk VM with no pending import must not require a slow slot.
	q := &workQueue{st: st}
	if q.needsSlowSlot(ctx, target) {
		t.Fatal("existing observed disk instance was forced onto a slow import slot")
	}
	// Unobserved (create) disk VM must require a slow slot.
	unobserved := target
	unobserved.node.key.Name = "vm-new"
	unobserved.id = nativeID(unobserved.node.key)
	if !q.needsSlowSlot(ctx, unobserved) {
		t.Fatal("unobserved disk instance did not reserve a slow import slot")
	}
}

// A collection that has nothing to collect must not wait for running passes:
// a pending writer lock would stop every new pass behind one slow pass.
func TestFileCollectionWithoutWorkDoesNotWaitForPasses(t *testing.T) {
	q := &workQueue{}
	q.fileOperations.RLock()
	defer q.fileOperations.RUnlock()
	done := make(chan fileCollectionStatus, 1)
	go func() {
		status, _ := q.collectFiles(t.Context(), sourceSpec{})
		done <- status
	}()
	select {
	case status := <-done:
		if status.Reason != "apply_paused" {
			t.Fatalf("collection reason = %q", status.Reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("collection without work waited for a running pass")
	}
}

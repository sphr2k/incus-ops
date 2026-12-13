//go:build linux || darwin

package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestBoundUnmanagedDaemonStartUsesFreshIncusProcessEvidence(t *testing.T) {
	ctx := t.Context()
	store := newPolicyJournal(t)
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: "app"}
	rev, err := store.ActivateSnapshotWithBindings(ctx, journal.Revision{}, strings.Repeat("a", 40), 1, []manifest.Identity{key})
	if err != nil {
		t.Fatal(err)
	}
	incarnation := uuid.NewString()
	grant := ownedPolicyGrantForUUID(t, store, rev, key, incarnation)
	entry, err := store.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeMembers(t, false)
	client, err := incusapi.Connect(ctx, f.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	writer, err := incusapi.NewWriter(client)
	if err != nil {
		t.Fatal(err)
	}
	config := entry.Applied.Marker.Values()
	config["volatile.uuid"] = incarnation
	live := api.Instance{InstancePut: api.InstancePut{Config: config}, Name: key.Name, Project: key.Project,
		StatusCode: api.Stopped, LastUsedAt: time.Now().Add(-time.Hour).UTC()}
	q := workQueue{}
	enabled := true
	n := node{key: key, instance: &manifest.Instance{APIVersion: manifest.LifecycleVersion,
		Spec: manifest.InstanceSpec{PowerState: "Unmanaged", AutoStart: &enabled, AutoRestart: &enabled}}}
	read := func(pid int) func(*api.Instance) bool {
		f.mu.Lock()
		f.daemonPID = pid
		f.instances[key.Name] = &live
		f.mu.Unlock()
		return q.boundDaemonStart(ctx, writer, n, rev, grant.ResourceID)
	}
	if read(0) != nil || read(100) != nil || read(100) != nil {
		t.Fatal("missing or unchanged daemon evidence allowed a start")
	}
	event := read(101)
	if event == nil || !event(&live) || read(101) != nil {
		t.Fatal("daemon replacement did not allow exactly one evaluation")
	}
	manual := live
	manual.LastUsedAt = time.Now().UTC()
	if event(&manual) {
		t.Fatal("an intervening startup permitted replay on a later manual stop")
	}
	live.StatusCode = api.Running
	if read(102) != nil {
		t.Fatal("daemon replacement scheduled a second start for a running workload")
	}
	live.StatusCode = api.Stopped
	if read(102) != nil {
		t.Fatal("stopped state was mistaken for a new event")
	}
	n.instance.Spec.AutoStart = nil
	if read(103) != nil {
		t.Fatal("autoRestart alone accepted a daemon start event")
	}
	n.instance.Spec.AutoStart = &enabled
	if read(104) != nil {
		t.Fatal("enabling autoStart replayed a daemon replacement")
	}
	live.Config["volatile.uuid"] = uuid.NewString()
	if read(105) != nil {
		t.Fatal("a replacement workload inherited the old daemon sample")
	}
}

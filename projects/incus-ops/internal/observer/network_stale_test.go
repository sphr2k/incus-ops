package observer

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/lxc/incus/v7/shared/api"
)

func TestClusterInstanceEventStalesOnlyTheNamedInstancesNetwork(t *testing.T) {
	onA := Scope{Project: "lab", Kind: InstanceType, Member: "a"}
	onB := Scope{Project: "lab", Kind: InstanceType, Member: "b"}
	fresh := map[Key]time.Time{{onA, "web"}: time.Now(), {onB, "envoy"}: time.Now(), {onA, "db"}: time.Now()}
	instances := func(int) bool { return true }

	stale, all, changed := staleNetworks(invalidations{lists: map[int]struct{}{0: {}}, names: map[string]struct{}{"envoy": {}}}, fresh, instances)
	if all || !changed || !slices.Equal(stale, []Key{{onB, "envoy"}}) {
		t.Fatalf("named event: stale %v, all %v, changed %v", stale, all, changed)
	}

	stale, all, _ = staleNetworks(invalidations{lists: map[int]struct{}{0: {}}, names: map[string]struct{}{"envoy": {}}, anonymous: true}, fresh, instances)
	if !all || len(stale) != len(fresh) {
		t.Fatalf("an event without a name must stale every network: %v %v", stale, all)
	}

	stale, all, _ = staleNetworks(invalidations{lists: map[int]struct{}{0: {}}}, fresh, instances)
	if !all || len(stale) != len(fresh) {
		t.Fatalf("a held list reread without events must stale every network: %v %v", stale, all)
	}
}

func TestClusterEventsRecordTheInstanceTheyName(t *testing.T) {
	c := &Controller{project: "lab", members: map[string]string{"a": "a"}}
	named := lifecycleEvent(t, "/1.0/instances/envoy?project=lab", api.EventLifecycleInstanceUpdated)
	if name, ok := c.instanceEventName(named); !ok || name != "envoy" {
		t.Fatalf("instance event: %q %v", name, ok)
	}
	volume := lifecycleEvent(t, "/1.0/storage-pools/local/volumes/custom/data?project=lab", api.EventLifecycleStorageVolumeUpdated)
	if name, ok := c.instanceEventName(volume); !ok || name != "" {
		t.Fatalf("volume event: %q %v", name, ok)
	}
	renamed := lifecycleEvent(t, "/1.0/instances/envoy?project=lab", api.EventLifecycleInstanceRenamed)
	if _, ok := c.instanceEventName(renamed); ok {
		t.Fatal("a rename must not be attributed to one name")
	}
}

func lifecycleEvent(t *testing.T, source, action string) api.Event {
	t.Helper()
	metadata, err := json.Marshal(api.EventLifecycle{Action: action, Source: source})
	if err != nil {
		t.Fatal(err)
	}
	return api.Event{Type: api.EventTypeLifecycle, Project: "lab", Metadata: metadata}
}

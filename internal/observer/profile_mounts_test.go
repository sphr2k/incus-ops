package observer

import (
	"reflect"
	"testing"

	"github.com/lxc/incus/v7/shared/api"
)

func TestProfileObservationCarriesOnlyManagedStorageReferences(t *testing.T) {
	key := Key{Scope: Scope{Kind: ProfileType, Project: "fixture"}, Name: "profile"}
	value := api.Profile{Project: "fixture", ProfilePut: api.ProfilePut{Devices: map[string]map[string]string{
		"data": {"type": "disk", "pool": "local", "source": "data/subpath", "path": "/data"},
		"root": {"type": "disk", "pool": "local", "path": "/"},
		"host": {"type": "disk", "source": "/fixture", "path": "/native"},
		"net":  {"type": "nic", "network": "test"},
	}}}
	cached, err := profileItem(key, value)
	if err != nil {
		t.Fatal(err)
	}
	profile := cached.(*ObservedProfile).TypedSpec()
	want := []StorageMount{{Pool: "local", Source: "data/subpath"}}
	if !reflect.DeepEqual(profile.StorageMounts, want) {
		t.Fatalf("unexpected managed storage projection: %v", profile.StorageMounts)
	}
	copy := profile.DeepCopy()
	copy.StorageMounts[0].Source = "changed"
	if !reflect.DeepEqual(profile.StorageMounts, want) {
		t.Fatal("profile deep copy mutated the original observation")
	}
}

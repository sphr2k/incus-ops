package manifest

import (
	"strings"
	"testing"
)

func TestClusterPlacement(t *testing.T) {
	const volume = `
apiVersion: incus-ops.io/v1alpha1
kind: StorageVolume
metadata: {name: data}
spec: {pool: local, placement: {member: NODE}}
`
	const instance = `
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: app}
spec:
  placement: {member: node-a}
  storagePool: local
  mounts: {data: {volume: data, path: /data}}
  incus: {type: container}
`
	a := strings.ReplaceAll(volume, "NODE", "node-a")
	b := strings.ReplaceAll(volume, "NODE", "node-b")
	for _, tt := range []struct {
		name, input string
		want        bool
	}{
		{"same name on two members", instance + "---" + a + "---" + b, true},
		{"volume only on wrong member", instance + "---" + b, false},
		{"duplicate local identity", a + "---" + a, false},
		{"unenrolled member", volume, false},
		{"missing placement", strings.ReplaceAll(a, ", placement: {member: node-a}", ""), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecodeCluster("lab", []string{"node-a", "node-b"}, strings.NewReader(tt.input))
			if (err == nil) != tt.want {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
	members := []string{"node-a", "node-b"}
	set, err := DecodeClusterFiles("lab", members, [][]byte{[]byte(instance), []byte(a), []byte(b)})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := EncodeClusterSnapshot(set, members)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DecodeClusterSnapshot(snapshot, members)
	if err != nil || len(restored.StorageVolumes) != 2 || restored.StorageVolumes[1].Spec.Placement.Member != "node-b" {
		t.Fatalf("cluster snapshot restore lost placement: %v", err)
	}
	if _, err := DecodeClusterSnapshot(snapshot, members[:1]); err == nil {
		t.Fatal("snapshot restored with missing enrollment")
	}
	if _, err := DecodeSnapshot(snapshot); err == nil {
		t.Fatal("standalone restore accepted cluster snapshot")
	}

	if _, err := Decode("lab", strings.NewReader(a)); err == nil {
		t.Fatal("standalone decoder accepted placement")
	}
}

func TestManagementPoolsResolveClusterVolumeMembers(t *testing.T) {
	devices := map[string]map[string]string{"root": {"pool": "local", "path": "/"}, "data": {"pool": "local", "path": "/data", "source": "data"}}
	role := Instance{Metadata: Metadata{Project: "lab"}, Spec: InstanceSpec{Placement: &Placement{Member: "node-a"}, Incus: InstanceFields{Devices: &devices}, DependsOn: []Reference{{Kind: StorageVolumeKind, Pool: "local", Name: "data", Member: "node-a"}}}}
	volume := StorageVolume{Metadata: Metadata{Project: "lab", Name: "data"}, Spec: StorageVolumeSpec{Pool: "local", Placement: &Placement{Member: "node-a"}}}
	set := Set{StorageVolumes: []StorageVolume{volume}, StoragePools: []StoragePool{{Metadata: Metadata{Name: "local"}}}}
	plan := BootstrapPlan{Reconciler: role, Broker: role}
	if _, err := set.managementPools(plan); err != nil {
		t.Fatal(err)
	}
	set.StorageVolumes[0].Spec.Placement = &Placement{Member: "node-b"}
	if _, err := set.managementPools(plan); err == nil {
		t.Fatal("wrong-member mount accepted")
	}
}

func TestVolumePlacementTransitionRejectsRelocationButAllowsIndependentDeclarations(t *testing.T) {
	volume := func(pool, member string) StorageVolume {
		return StorageVolume{Metadata: Metadata{Name: "data", Project: "lab"}, Spec: StorageVolumeSpec{Pool: pool, Placement: &Placement{Member: member}}}
	}
	previous := Set{StorageVolumes: []StorageVolume{volume("local", "node-a")}}
	for _, tc := range []struct {
		name   string
		next   []StorageVolume
		reject bool
	}{
		{"unchanged", []StorageVolume{volume("local", "node-a")}, false},
		{"moved to another member", []StorageVolume{volume("local", "node-b")}, true},
		{"same name added on another member", []StorageVolume{volume("local", "node-a"), volume("local", "node-b")}, false},
		{"removed", nil, false},
		{"other pool on another member", []StorageVolume{volume("other", "node-b")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckVolumePlacementTransition(previous, Set{StorageVolumes: tc.next}); (err != nil) != tc.reject {
				t.Fatalf("reject = %v, want %v: %v", err != nil, tc.reject, err)
			}
		})
	}
}

func TestInstancePlacementTransition(t *testing.T) {
	instance := func(project, member string) Instance {
		return Instance{Metadata: Metadata{Name: "app", Project: project}, Spec: InstanceSpec{Placement: &Placement{Member: member}}}
	}
	previous := Set{Instances: []Instance{instance("lab", "node-a")}}
	for _, tc := range []struct {
		project, member string
		reject          bool
	}{
		{"lab", "node-a", false}, {"lab", "node-b", true}, {"other", "node-b", false},
	} {
		next := Set{Instances: []Instance{instance(tc.project, tc.member)}}
		if err := CheckInstancePlacementTransition(previous, next); (err != nil) != tc.reject {
			t.Fatalf("unexpected result for %s/%s: %v", tc.project, tc.member, err)
		}
	}
}

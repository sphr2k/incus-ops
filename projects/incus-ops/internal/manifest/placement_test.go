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
	if _, err := Decode("lab", strings.NewReader(a)); err == nil {
		t.Fatal("standalone decoder accepted placement")
	}
}

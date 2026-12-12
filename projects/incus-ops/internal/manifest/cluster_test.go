package manifest

import (
	"strings"
	"testing"
)

const (
	clusterXPS   = "5d0c2a6e-8f0b-4b8e-9a51-3c1f7d2e4b60"
	clusterOCI   = "9b7e4f12-6c3a-4d85-b0e9-1a2f3c4d5e6f"
	clusterEpoch = "0f8e7d6c-5b4a-4392-8170-6e5d4c3b2a19"
)

var clusterPinValue = strings.Repeat("2b", 32)

const clusterBlock = `  cluster:
    standaloneMember: xps
    members:
      - name: xps
        enrollment: ` + clusterXPS + `
        pools: [local]
      - name: oci
        enrollment: ` + clusterOCI + `
        pools: [local, fast]
        broker:
          address: 198.51.100.20:7443
          epoch: ` + clusterEpoch + `
          pins: [PIN]
`

// clusterManifests renders a management deployment with a workload on
// member oci. Without a cluster block it is the standalone deployment the
// block switches; placement is then left out.
func clusterManifests(cluster bool) string {
	placement := func(member string) string {
		if !cluster {
			return ""
		}
		return "  placement: {member: " + member + "}\n"
	}
	role := func(name, mode string) string {
		return `---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: ` + name + `, project: test}
spec:
` + placement("xps") + `  source:
    oci: {registry: https://ghcr.io, repository: example/release, digest: sha256:` + strings.Repeat("c", 64) + `}
  networkRef: {kind: Network, name: bridge}
  storagePool: local
  powerState: Running
  incus:
    type: container
    architecture: x86_64
    config: {oci.entrypoint: /ko-app/incus-ops ` + mode + ` run}
`
	}
	block := ""
	if cluster {
		block = strings.ReplaceAll(clusterBlock, "PIN", clusterPinValue)
	}
	return `apiVersion: incus-ops.io/v1alpha1
kind: Project
metadata: {name: test}
spec:
  incus:
    config: {features.images: "true", features.profiles: "true", features.storage.volumes: "true"}
---
apiVersion: incus-ops.io/v1alpha1
kind: StoragePool
metadata: {name: local}
spec: {deletionPolicy: Retain, incus: {driver: dir}}
---
apiVersion: incus-ops.io/v1alpha1
kind: Network
metadata: {name: bridge}
spec: {type: bridge, existing: true}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: local-files, project: test}
spec: {type: localFile, localFile: {volume: ops-inputs, directory: management}}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: broker-files, project: test}
spec: {type: localFile, localFile: {volume: ops-broker-inputs, directory: secrets}}
---
apiVersion: incus-ops.io/v1alpha1
kind: IncusOps
metadata: {name: incus-ops, project: test}
spec:
  reconcilerRef: {name: controller}
  brokerRef: {name: secrets}
  brokerProviders: [broker-files]
  credentials:
    incusClientCertificate: {provider: local-files, key: client.crt}
    incusClientKey: {provider: local-files, key: client.key}
` + block + role("controller", "reconcile") + role("secrets", "broker") + `---
apiVersion: incus-ops.io/v1alpha1
kind: StorageVolume
metadata: {name: data, project: test}
spec:
` + placement("oci") + `  pool: local
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: app, project: test}
spec:
` + placement("oci") + `  storagePool: local
  mounts: {data: {volume: data, path: /data}}
  incus: {type: container}
`
}

func TestClusterDeclarationMakesAClusterManifest(t *testing.T) {
	set, err := Decode("test", strings.NewReader(clusterManifests(true)))
	if err != nil {
		t.Fatal(err)
	}
	cluster := set.Cluster()
	if cluster == nil || cluster.StandaloneMember != "xps" || len(cluster.Members) != 2 {
		t.Fatalf("cluster declaration lost: %+v", cluster)
	}
	// A runtime enrollment must name exactly the declared members.
	if _, err := DecodeCluster("test", []string{"oci", "xps"}, strings.NewReader(clusterManifests(true))); err != nil {
		t.Fatalf("matching runtime enrollment rejected: %v", err)
	}
	if _, err := DecodeCluster("test", []string{"xps"}, strings.NewReader(clusterManifests(true))); err == nil {
		t.Fatal("runtime enrollment that differs from the declaration accepted")
	}
	// The standalone snapshot format keeps the declaration and its placement.
	snapshot, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DecodeSnapshot(snapshot)
	if err != nil || !restored.Cluster().Equal(cluster) {
		t.Fatalf("snapshot lost the cluster declaration: %v", err)
	}
	// Without the declaration placement stays a cluster-only field.
	if _, err := Decode("test", strings.NewReader(strings.Replace(clusterManifests(true), strings.ReplaceAll(clusterBlock, "PIN", clusterPinValue), "", 1))); err == nil {
		t.Fatal("placement accepted without a cluster declaration")
	}
	if _, err := Decode("test", strings.NewReader(clusterManifests(false))); err != nil {
		t.Fatalf("standalone deployment rejected: %v", err)
	}
	// Cluster mode does not prune: a lifecycle IncusOps pauses it.
	paused := strings.Replace(clusterManifests(true), "apiVersion: incus-ops.io/v1alpha1\nkind: IncusOps", "apiVersion: "+LifecycleVersion+"\nkind: IncusOps", 1)
	paused = strings.Replace(paused, "  brokerProviders:", "  prune: false\n  brokerProviders:", 1)
	if _, err := Decode("test", strings.NewReader(paused)); err != nil {
		t.Fatalf("cluster declaration with prune paused rejected: %v", err)
	}
}

func TestClusterDeclarationRejectsInconsistentEnrollment(t *testing.T) {
	for name, edit := range map[string][2]string{
		"unenrolled standalone member": {"standaloneMember: xps", "standaloneMember: other"},
		"missing standalone member":    {"    standaloneMember: xps\n", ""},
		"duplicate member":             {"- name: oci", "- name: xps"},
		"duplicate enrollment":         {clusterOCI, clusterXPS},
		"non-canonical enrollment":     {clusterXPS, strings.ToUpper(clusterXPS)},
		"no pools":                     {"pools: [local]\n", "pools: []\n"},
		"duplicate pool":               {"pools: [local, fast]", "pools: [local, local]"},
		"broker without port":          {"198.51.100.20:7443", "198.51.100.20"},
		"broker URL":                   {"198.51.100.20:7443", "https://198.51.100.20:7443"},
		"broker without epoch":         {"          epoch: " + clusterEpoch + "\n", ""},
		"broker without pins":          {"pins: [" + clusterPinValue + "]", "pins: []"},
		"invalid pin":                  {"pins: [" + clusterPinValue + "]", "pins: [" + strings.ToUpper(clusterPinValue) + "]"},
		"member without broker": {"        broker:\n          address: 198.51.100.20:7443\n          epoch: " + clusterEpoch +
			"\n          pins: [" + clusterPinValue + "]\n", ""},
		"broker on standalone member": {"        pools: [local]\n      - name: oci", "        pools: [local]\n        broker: {address: 198.51.100.21:7443, epoch: " +
			clusterEpoch + ", pins: [" + clusterPinValue + "]}\n      - name: oci"},
		"role off the standalone member": {"spec:\n  placement: {member: xps}\n  source:", "spec:\n  placement: {member: oci}\n  source:"},
		"workload without placement":     {"  placement: {member: oci}\n  storagePool: local", "  storagePool: local"},
		"unenrolled placement":           {"  placement: {member: oci}\n  storagePool: local", "  placement: {member: other}\n  storagePool: local"},
		"unapproved volume pool":         {"pools: [local, fast]", "pools: [fast]"},
		"enabled prune":                  {"apiVersion: incus-ops.io/v1alpha1\nkind: IncusOps", "apiVersion: " + LifecycleVersion + "\nkind: IncusOps"},
	} {
		t.Run(name, func(t *testing.T) {
			input := clusterManifests(true)
			if !strings.Contains(input, edit[0]) {
				t.Fatalf("fixture lacks %q", edit[0])
			}
			input = strings.Replace(input, edit[0], edit[1], 1)
			if _, err := Decode("test", strings.NewReader(input)); err == nil {
				t.Fatal("inconsistent cluster declaration accepted")
			}
		})
	}
}

func TestClusterConfigFileRendersTheRuntimeEnrollment(t *testing.T) {
	set, err := Decode("test", strings.NewReader(clusterManifests(true)))
	if err != nil {
		t.Fatal(err)
	}
	data, err := set.Cluster().ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"standaloneMember":"xps","members":[` +
		`{"name":"xps","enrollment":"` + clusterXPS + `","pools":["local"]},` +
		`{"name":"oci","enrollment":"` + clusterOCI + `","pools":["local","fast"],"broker":{"origin":"https://198.51.100.20:7443","epoch":"` +
		clusterEpoch + `","pins":["` + clusterPinValue + `"]}}]}` + "\n"
	if string(data) != want {
		t.Fatalf("cluster config\n got %s\nwant %s", data, want)
	}
	again, _ := set.Cluster().ConfigFile()
	if string(again) != string(data) {
		t.Fatal("rendering is not deterministic")
	}
}

func TestManagementTransitionSwitchesToClusterMode(t *testing.T) {
	previous, err := Decode("test", strings.NewReader(clusterManifests(false)))
	if err != nil {
		t.Fatal(err)
	}
	next, err := Decode("test", strings.NewReader(clusterManifests(true)))
	if err != nil {
		t.Fatal(err)
	}
	transition, err := next.ManagementTransition(previous)
	if err != nil {
		t.Fatalf("cluster switch rejected as a handoff: %v", err)
	}
	if !transition.Cluster || transition.ImageChanged {
		t.Fatalf("unexpected transition %+v", transition)
	}
	from, _ := previous.ManagementIdentity()
	to, _ := next.ManagementIdentity()
	if from == "" || from == to {
		t.Fatal("the cluster declaration does not change the management identity")
	}
	if _, err := next.ManagementUpgrade(previous); err == nil {
		t.Fatal("cluster switch admitted as a digest-only upgrade")
	}
	if _, err := previous.ManagementTransition(next); err == nil {
		t.Fatal("return to standalone mode admitted as a handoff")
	}
	if _, err := next.ManagementTransition(next); err == nil {
		t.Fatal("unchanged cluster declaration admitted as a handoff")
	}
	pools, err := Decode("test", strings.NewReader(strings.Replace(clusterManifests(true), "pools: [local, fast]", "pools: [local, fast, bulk]", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if transition, err := pools.ManagementTransition(next); err != nil || !transition.Cluster {
		t.Fatalf("approved pool change rejected: %v", err)
	}
	reenrolled, err := Decode("test", strings.NewReader(strings.Replace(clusterManifests(true), clusterOCI, "3e1d9c7b-2a4f-4c6e-8b0d-5f7a9c1e3b5d", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reenrolled.ManagementTransition(next); err == nil {
		t.Fatal("re-enrollment admitted as a handoff")
	}
}

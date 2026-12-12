package manifest

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
)

const clusterBlock = `  cluster:
    standaloneMember: xps
    members:
      - name: xps
        pools: [local]
      - name: oci
        pools: [local]
        broker: {address: "10.20.0.12:7443"}
`

// clusterYAML declares both management roles and one workload on each
// member. cluster is the IncusOps.spec.cluster block, roleMember the
// placement of both roles, and network the role network.
func clusterYAML(cluster, roleMember, network string) string {
	placement := func(member string) string {
		if member == "" {
			return ""
		}
		return "  placement: {member: " + member + "}\n"
	}
	role := func(name, mode string) string {
		return fmt.Sprintf(`---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata:
  name: %s
  project: test
spec:
  source:
    oci:
      registry: https://ghcr.io
      repository: example/release
      digest: sha256:%s
  networkRef: {kind: Network, name: %s}
  storagePool: local
  powerState: Running
%s  incus:
    type: container
    architecture: x86_64
    config:
      oci.entrypoint: /ko-app/incus-ops %s run
`, name, strings.Repeat("c", 64), network, placement(roleMember), mode)
	}
	workload := func(name, member string) string {
		return fmt.Sprintf(`---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: %s, project: test}
spec:
%s  storagePool: local
  incus: {type: container}
`, name, placement(member))
	}
	workloadMember := map[bool][2]string{true: {"xps", "oci"}, false: {"", ""}}[cluster != ""]
	return `apiVersion: incus-ops.io/v1alpha1
kind: Project
metadata:
  name: test
spec:
  incus:
    config:
      features.images: "true"
      features.profiles: "true"
      features.storage.volumes: "true"
---
apiVersion: incus-ops.io/v1alpha1
kind: StoragePool
metadata:
  name: local
spec:
  deletionPolicy: Retain
  incus:
    driver: dir
---
apiVersion: incus-ops.io/v1alpha1
kind: Network
metadata:
  name: bridge
spec:
  type: bridge
  existing: true
---
apiVersion: incus-ops.io/v1alpha1
kind: Network
metadata:
  name: overlay
spec:
  type: ovn
  existing: true
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata:
  name: local-files
  project: test
spec:
  type: localFile
  localFile:
    volume: ops-inputs
    directory: management
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata:
  name: broker-files
  project: test
spec:
  type: localFile
  localFile:
    volume: ops-broker-inputs
    directory: secrets
---
apiVersion: incus-ops.io/v1alpha1
kind: IncusOps
metadata:
  name: incus-ops
  project: test
spec:
  reconcilerRef:
    name: controller
  brokerRef:
    name: secrets
  brokerProviders: [broker-files]
  credentials:
    incusClientCertificate: {provider: local-files, key: client.crt}
    incusClientKey: {provider: local-files, key: client.key}
` + cluster + role("controller", "reconcile") + role("secrets", "broker") +
		workload("web", workloadMember[0]) + workload("edge", workloadMember[1])
}

func decodeCluster(t *testing.T, doc string) Set {
	t.Helper()
	set, err := Decode("test", strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestClusterBlockRendersTheReconcilerConfig(t *testing.T) {
	set := decodeCluster(t, clusterYAML(clusterBlock, "xps", "overlay"))
	cluster := set.Cluster()
	if cluster == nil || cluster.StandaloneMember != "xps" || len(cluster.Members) != 2 || cluster.Member("oci").Broker.Address != "10.20.0.12:7443" {
		t.Fatalf("cluster block not decoded: %+v", cluster)
	}
	xps, oci := uuid.New(), uuid.New()
	data, err := cluster.ConfigFile(map[string]uuid.UUID{"xps": xps, "oci": oci})
	if err != nil {
		t.Fatal(err)
	}
	again, err := cluster.ConfigFile(map[string]uuid.UUID{"oci": oci, "xps": xps})
	if err != nil || string(again) != string(data) {
		t.Fatal("rendering is not deterministic")
	}
	var file struct {
		StandaloneMember string `json:"standaloneMember"`
		Members          []struct {
			Name       string          `json:"name"`
			Enrollment string          `json:"enrollment"`
			Pools      []string        `json:"pools"`
			Broker     json.RawMessage `json:"broker"`
		} `json:"members"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`{"origin":"https://10.20.0.12:7443","epoch":"%s"}`, BrokerEpoch(oci))
	if file.StandaloneMember != "xps" || len(file.Members) != 2 || file.Members[0].Name != "xps" ||
		file.Members[0].Enrollment != xps.String() || file.Members[0].Broker != nil ||
		file.Members[1].Enrollment != oci.String() || string(file.Members[1].Broker) != want {
		t.Fatalf("unexpected cluster config: %s", data)
	}
	epoch, repeated := BrokerEpoch(oci), BrokerEpoch(oci)
	if epoch == BrokerEpoch(xps) || epoch != repeated || epoch == oci {
		t.Fatal("broker epochs are not stable and distinct per enrollment")
	}
	for name, enrollments := range map[string]map[string]uuid.UUID{
		"unresolved member": {"xps": xps},
		"shared enrollment": {"xps": xps, "oci": xps},
		"unknown member":    {"xps": xps, "oci": oci, "other": uuid.New()},
	} {
		if _, err := cluster.ConfigFile(enrollments); err == nil {
			t.Fatalf("%s rendered", name)
		}
	}
	pinned := decodeCluster(t, clusterYAML(strings.Replace(clusterBlock, "- name: xps\n", "- name: xps\n        enrollment: "+xps.String()+"\n", 1), "xps", "overlay")).Cluster()
	if _, err := pinned.ConfigFile(map[string]uuid.UUID{"xps": uuid.New(), "oci": oci}); err == nil {
		t.Fatal("a marker other than the declared enrollment rendered")
	}
	if _, err := pinned.ConfigFile(map[string]uuid.UUID{"xps": xps, "oci": oci}); err != nil {
		t.Fatal(err)
	}
}

func TestClusterBlockValidation(t *testing.T) {
	enrollment := uuid.New().String()
	for _, tc := range []struct {
		name, cluster, roleMember, network string
	}{
		{"standalone member not enrolled", strings.Replace(clusterBlock, "standaloneMember: xps", "standaloneMember: other", 1), "xps", "overlay"},
		{"standalone member declares a broker", strings.Replace(clusterBlock, "- name: xps\n        pools: [local]\n", "- name: xps\n        pools: [local]\n        broker: {address: \"10.20.0.11:7443\"}\n", 1), "xps", "overlay"},
		{"member without broker", strings.Replace(clusterBlock, "        broker: {address: \"10.20.0.12:7443\"}\n", "", 1), "xps", "overlay"},
		{"broker host name", strings.Replace(clusterBlock, "10.20.0.12:7443", "broker.example:7443", 1), "xps", "overlay"},
		{"broker without port", strings.Replace(clusterBlock, "10.20.0.12:7443", "10.20.0.12", 1), "xps", "overlay"},
		{"broker loopback", strings.Replace(clusterBlock, "10.20.0.12:7443", "127.0.0.1:7443", 1), "xps", "overlay"},
		{"member without pools", strings.Replace(clusterBlock, "- name: oci\n        pools: [local]\n", "- name: oci\n        pools: []\n", 1), "xps", "overlay"},
		{"duplicate member", strings.Replace(clusterBlock, "- name: oci", "- name: xps", 1), "xps", "overlay"},
		{"non-canonical enrollment", strings.Replace(clusterBlock, "- name: oci\n", "- name: oci\n        enrollment: "+strings.ToUpper(enrollment)+"\n", 1), "xps", "overlay"},
		{"shared enrollment", strings.Replace(strings.Replace(clusterBlock, "- name: oci\n", "- name: oci\n        enrollment: "+enrollment+"\n", 1), "- name: xps\n", "- name: xps\n        enrollment: "+enrollment+"\n", 1), "xps", "overlay"},
		{"roles on another member", clusterBlock, "oci", "overlay"},
		{"roles without placement", clusterBlock, "", "overlay"},
		{"broker network spans no members", clusterBlock, "xps", "bridge"},
		{"unknown field", strings.Replace(clusterBlock, "pools: [local]\n", "pools: [local]\n        pins: [abc]\n", 1), "xps", "overlay"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Decode("test", strings.NewReader(clusterYAML(tc.cluster, tc.roleMember, tc.network))); err == nil {
				t.Fatal("invalid cluster manifest accepted")
			}
		})
	}
	// A declared subnet of the broker role network must contain each member
	// broker address.
	subnet := func(cidr string) error {
		set := decodeCluster(t, clusterYAML(clusterBlock, "xps", "overlay"))
		set.Networks = append([]Network(nil), set.Networks...)
		for i := range set.Networks {
			if set.Networks[i].Metadata.Name == "overlay" {
				set.Networks[i].Spec.Config = map[string]string{"ipv4.address": cidr}
			}
		}
		return set.validateCluster()
	}
	if err := subnet("10.20.0.1/24"); err != nil {
		t.Fatal(err)
	}
	for _, cidr := range []string{"10.30.0.1/24", "10.20.0.12/24"} {
		if err := subnet(cidr); err == nil {
			t.Fatalf("broker address outside the host range of %s accepted", cidr)
		}
	}
	// A runtime enrollment must name exactly the declared members.
	if _, err := DecodeCluster("test", []string{"xps"}, strings.NewReader(clusterYAML(clusterBlock, "xps", "overlay"))); err == nil {
		t.Fatal("cluster block accepted against another runtime enrollment")
	}
	if _, err := DecodeCluster("test", []string{"oci", "xps"}, strings.NewReader(clusterYAML(clusterBlock, "xps", "overlay"))); err != nil {
		t.Fatal(err)
	}
	// A local volume uses a pool approved on its member.
	volume := "---\napiVersion: incus-ops.io/v1alpha1\nkind: StorageVolume\nmetadata: {name: data, project: test}\nspec: {pool: other, placement: {member: oci}}\n"
	if _, err := Decode("test", strings.NewReader(clusterYAML(clusterBlock, "xps", "overlay")+volume)); err == nil {
		t.Fatal("volume in an unapproved pool accepted")
	}
	if _, err := Decode("test", strings.NewReader(clusterYAML(clusterBlock, "xps", "overlay")+strings.Replace(volume, "pool: other", "pool: local", 1))); err != nil {
		t.Fatal(err)
	}
}

func TestClusterModeRequiresPruneDisabled(t *testing.T) {
	set := decodeCluster(t, clusterYAML(clusterBlock, "xps", "overlay"))
	incusOps := *set.IncusOps
	incusOps.APIVersion = LifecycleVersion
	set.IncusOps = &incusOps
	if err := set.validateCluster(); err == nil || !strings.Contains(err.Error(), "prune: false") {
		t.Fatalf("pruning cluster manifest accepted: %v", err)
	}
	disabled := false
	set.IncusOps.Spec.Prune = &disabled
	if err := set.validateCluster(); err != nil {
		t.Fatal(err)
	}
}

func TestClusterBlockIsAManagementTransition(t *testing.T) {
	standalone := decodeCluster(t, clusterYAML("", "", "overlay"))
	cluster := decodeCluster(t, clusterYAML(clusterBlock, "xps", "overlay"))
	before, err := standalone.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	after, err := cluster.ManagementIdentity()
	if err != nil || after == before {
		t.Fatalf("the cluster block does not change the management identity: %v", err)
	}
	transition, err := cluster.ManagementTransition(standalone)
	if err != nil || !transition.Cluster || transition.ImageChanged {
		t.Fatalf("standalone to cluster is not a cluster handoff: %+v %v", transition, err)
	}
	if _, err := cluster.ManagementUpgrade(standalone); err == nil {
		t.Fatal("a cluster switch passed as an image-only upgrade")
	}
	if _, err := standalone.ManagementTransition(cluster); err == nil {
		t.Fatal("a cluster deployment returned to standalone mode")
	}
	if _, err := cluster.ManagementTransition(cluster); err == nil {
		t.Fatal("an unchanged declaration is a handoff")
	}
	pools := decodeCluster(t, clusterYAML(strings.Replace(clusterBlock, "- name: oci\n        pools: [local]\n", "- name: oci\n        pools: [local, fast]\n", 1), "xps", "overlay"))
	if transition, err := pools.ManagementTransition(cluster); err != nil || !transition.Cluster {
		t.Fatalf("an approved pool cannot be added: %v", err)
	}
	enrollment := uuid.New().String()
	pin := func(value string) Set {
		return decodeCluster(t, clusterYAML(strings.Replace(clusterBlock, "- name: oci\n", "- name: oci\n        enrollment: "+value+"\n", 1), "xps", "overlay"))
	}
	if _, err := pin(enrollment).ManagementTransition(cluster); err != nil {
		t.Fatalf("pinning the resolved enrollment is refused: %v", err)
	}
	if _, err := pin(uuid.New().String()).ManagementTransition(pin(enrollment)); err == nil {
		t.Fatal("a re-enrollment passed as a handoff")
	}
	added := decodeCluster(t, clusterYAML(clusterBlock+"      - name: arm\n        pools: [local]\n        broker: {address: \"10.20.0.13:7443\"}\n", "xps", "overlay"))
	if _, err := added.ManagementTransition(cluster); err == nil {
		t.Fatal("a new member passed as a handoff")
	}
}

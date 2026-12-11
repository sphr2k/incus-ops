package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

const sample = `---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "StorageVolume",
  metadata: {
    name: "data",
  },
  spec: {
    pool: "local",
  },
}
---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "Instance",
  metadata: {
    name: "workload",
  },
  spec: {
    incus: {
      type: "container",
      devices: {
        data: {
          type: "disk",
          pool: "local",
          path: "/data",
          source: "data",
        },
      },
    },
  },
}
`

func TestSnapshotGraphMapsObservedVolumeAndStatusToDependentInstance(t *testing.T) {
	set, err := manifest.Decode("test", strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	graph, err := compileGraph(set, "test", []string{"local"}, reconcile.LaunchConfig{})
	if err != nil {
		t.Fatal(err)
	}
	instance := manifest.Identity{Kind: manifest.InstanceKind, Project: "test", Name: "workload"}
	volume := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "test", Pool: "local", Name: "data"}
	observedVolume := observation(volume)
	if routes := graph.routes[eventKey{observer.VolumeType, observedVolume.Pointer().ID()}]; len(routes) != 2 ||
		!slices.Contains(routes, nativeID(instance)) || !slices.Contains(routes, nativeID(volume)) {
		t.Fatalf("volume observations map to %v", routes)
	}
	if routes := graph.routes[eventKey{statusType, nativeID(volume)}]; !slices.Equal(routes, []string{nativeID(instance)}) {
		t.Fatalf("volume status maps to %v", routes)
	}
	if routes := graph.routes[eventKey{observer.CoverageType, observedVolume.Scope.CoveragePointer().ID()}]; len(routes) != 2 {
		t.Fatalf("volume coverage maps to %v", routes)
	}
	if _, err := compileGraph(set, "another-project", []string{"local"}, reconcile.LaunchConfig{}); !errors.Is(err, errSnapshotScope) {
		t.Fatalf("unconfigured project accepted: %v", err)
	}
	if _, err := compileGraph(set, "test", []string{"different-pool"}, reconcile.LaunchConfig{}); !errors.Is(err, errSnapshotScope) {
		t.Fatalf("unconfigured pool accepted: %v", err)
	}
}

func TestSnapshotBlocksUnwiredSecretBinding(t *testing.T) {
	set := manifest.Set{
		Providers: []manifest.SecretProvider{{
			Metadata: manifest.Metadata{Project: "test", Name: "local"},
			Spec: manifest.SecretProviderSpec{
				Type: "localFile", LocalFile: &manifest.LocalFileSpec{Volume: "ops-workload-secrets", Directory: "private"},
			},
		}},
		Configurations: []manifest.Configuration{{
			Metadata: manifest.Metadata{Project: "test", Name: "workload-cfg"},
			Spec: manifest.ConfigurationSpec{
				Env: map[string]manifest.EnvProjection{
					"APP_KEY": {ValueFrom: &manifest.ValueFrom{SecretRef: &manifest.DirectSecretRef{Provider: "local", Key: "app.key"}}},
				},
			},
		}},
		Instances: []manifest.Instance{{
			Metadata: manifest.Metadata{Project: "test", Name: "workload"},
			Spec: manifest.InstanceSpec{
				ConfigurationRefs: []manifest.NamedReference{{Name: "workload-cfg"}},
				Incus:             manifest.InstanceFields{Type: api.InstanceTypeContainer},
			},
		}},
	}
	graph, err := compileGraph(set, "test", nil, reconcile.LaunchConfig{})
	if err != nil {
		t.Fatal(err)
	}
	id := nativeID(manifest.Identity{Kind: manifest.InstanceKind, Project: "test", Name: "workload"})
	if !graph.nodes[id].bound {
		t.Fatal("secret-bound workload was left eligible to start")
	}
}

func TestGraphProtectsConfiguredLaunchVolumesAndProfileMounts(t *testing.T) {
	set, err := manifest.Decode("test", strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	for _, reserved := range []reconcile.LaunchConfig{
		{Pool: "local", Wrapper: "data"},
		{Pool: "local", Contracts: "data"},
		{Pool: "local", Sockets: "data"},
	} {
		if _, err := compileGraph(set, "test", []string{"local"}, reserved); !errors.Is(err, errManagementStorage) {
			t.Fatalf("configured management alias accepted in snapshot: %v", err)
		}
	}
	graph := &graph{launch: reconcile.LaunchConfig{Pool: "local", Wrapper: "wrapped"}}
	for _, disk := range []observer.StorageMount{
		{Pool: "local", Source: "wrapped/file"},
		{Pool: "another-pool", Source: "ops-fixture"},
	} {
		if !graph.protectedProfile(&observer.ProfileSpec{StorageMounts: []observer.StorageMount{disk}}) {
			t.Fatal("profile containing management storage passed authorization")
		}
	}
	if graph.protectedProfile(&observer.ProfileSpec{StorageMounts: []observer.StorageMount{{Pool: "another-pool", Source: "wrapped"}}}) {
		t.Fatal("launch volume alias incorrectly reserved in a different pool")
	}
}

func TestGraphMountsIncusMetricsOnlyOnSelectedContainer(t *testing.T) {
	set, err := manifest.Decode("test", strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	set.IncusOps = &manifest.IncusOps{
		Metadata: manifest.Metadata{Project: "test"},
		Spec: manifest.IncusOpsSpec{
			MetricsConsumer: &manifest.NamedReference{Name: "workload"},
			Credentials: &manifest.ManagementCredentials{
				IncusClientCertificate: manifest.DirectSecretRef{Provider: "local", Key: "client.crt"},
				IncusClientKey:         manifest.DirectSecretRef{Provider: "local", Key: "client.key"},
			},
		},
	}
	set.Providers = []manifest.SecretProvider{{
		Metadata: manifest.Metadata{Project: "test", Name: "local"},
		Spec: manifest.SecretProviderSpec{
			Type: "localFile", LocalFile: &manifest.LocalFileSpec{Volume: "ops-credentials", Directory: "private"},
		},
	}}

	other := set.Instances[0]
	other.Metadata.Name = "other"
	set.Instances = append(set.Instances, other)
	graph, err := compileGraph(set, "test", []string{"local"}, reconcile.LaunchConfig{Pool: "local"})
	if err != nil {
		t.Fatal(err)
	}
	observedVolume := observer.Key{Scope: observer.Scope{
		Kind: observer.VolumeType, Project: "test", Pool: "local",
	}, Name: manifest.IncusMetricsVolume("workload")}
	for _, name := range []string{"workload", "other"} {
		id := nativeID(manifest.Identity{Kind: manifest.InstanceKind, Project: "test", Name: name})
		workload := graph.nodes[id]
		disk := (*workload.instance.Spec.Incus.Devices)["ops-incus-metrics"]
		if name == "workload" {
			if disk["readonly"] != "true" || disk["source"] != observedVolume.Name ||
				disk["path"] != manifest.IncusMetricsMount || !slices.Contains(workload.requires, observedVolume) {
				t.Fatalf("invalid consumer mount: %v", disk)
			}
		} else if disk != nil || slices.Contains(workload.requires, observedVolume) {
			t.Fatalf("other container received metrics access: %v", disk)
		}
	}
}

func TestGraphCompilesInlineDiskSource(t *testing.T) {
	const input = `apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: vm}
spec:
  source:
    disk:
      url: https://images.example.org/vm.qcow2.xz
      format: qcow2
      compression: xz
      sha256: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
  incus:
    type: virtual-machine
    architecture: x86_64
`
	set, err := manifest.Decode("test", strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	graph, err := compileGraph(set, "test", nil, reconcile.LaunchConfig{})
	if err != nil {
		t.Fatal(err)
	}
	id := nativeID(manifest.Identity{Kind: manifest.InstanceKind, Project: "test", Name: "vm"})
	node := graph.nodes[id]
	if node.diskImage == nil || node.diskImage.Architecture != "x86_64" ||
		*node.diskImage.Source.Disk != *set.Instances[0].Spec.Source.Disk || node.instance.Spec.Incus.Source != nil {
		t.Fatal("inline disk was not routed to the disk importer")
	}
	for name, invalid := range map[string]string{
		"missing architecture": strings.Replace(input, "    architecture: x86_64\n", "", 1),
		"wrong instance type":  strings.Replace(input, "virtual-machine", "container", 1),
		"two sources":          input + "    source: {type: image, fingerprint: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := manifest.Decode("test", strings.NewReader(invalid)); err == nil {
				t.Fatal("invalid inline disk accepted")
			}
		})
	}
}

func TestRecoveryTargetsSkipManagementRoles(t *testing.T) {
	set, err := manifest.Decode("test", strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	set.IncusOps = &manifest.IncusOps{
		Metadata: manifest.Metadata{Project: "test"},
		Spec: manifest.IncusOpsSpec{
			ReconcilerRef: manifest.NamedReference{Name: "workload"},
			BrokerRef:     manifest.NamedReference{Name: "other"},
			Credentials: &manifest.ManagementCredentials{
				IncusClientCertificate: manifest.DirectSecretRef{Provider: "local", Key: "client.crt"},
				IncusClientKey:         manifest.DirectSecretRef{Provider: "local", Key: "client.key"},
			},
		},
	}
	set.Providers = []manifest.SecretProvider{{
		Metadata: manifest.Metadata{Project: "test", Name: "local"},
		Spec: manifest.SecretProviderSpec{
			Type: "localFile", LocalFile: &manifest.LocalFileSpec{Volume: "ops-credentials", Directory: "private"},
		},
	}}
	other := set.Instances[0]
	other.Metadata.Name = "other"
	app := set.Instances[0]
	app.Metadata.Name = "app"
	set.Instances = append(set.Instances, other, app)
	graph, err := compileGraph(set, "test", []string{"local"}, reconcile.LaunchConfig{Pool: "local"})
	if err != nil {
		t.Fatal(err)
	}
	targets := recoveryTargets(graph)
	names := map[string]bool{}
	for _, target := range targets {
		if graph.managementRole(target.Key) {
			t.Fatalf("management role included in recovery targets: %v", target.Key)
		}
		names[target.Key.Name] = true
	}
	if !names["app"] || names["workload"] || names["other"] {
		t.Fatalf("unexpected recovery targets: %v", names)
	}
}

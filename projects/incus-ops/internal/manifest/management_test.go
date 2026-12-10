package manifest

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestManifestsExcludeManagementNamespace(t *testing.T) {
	tests := map[string]string{
		"instance": `{apiVersion: "incus-ops.io/v1alpha1", kind: "Instance", metadata: {name: "ops-fixture"}, spec: {incus: {type: "container"}}}`,
		"volume":   `{apiVersion: "incus-ops.io/v1alpha1", kind: "StorageVolume", metadata: {name: "OPS-fixture"}, spec: {pool: "local"}}`,
		"mount": `{apiVersion: "incus-ops.io/v1alpha1", kind: "Instance", metadata: {name: "workload"}, spec: {incus: {
		  type: "container", devices: {data: {type: "disk", pool: "local", source: "ops-fixture", path: "/data"}},
		}}}`,
		"profile": `{apiVersion: "incus-ops.io/v1alpha1", kind: "Instance", metadata: {name: "workload"}, spec: {incus: {
		  type: "container", profiles: ["ops-fixture"],
		}}}`,
		"dependency": `{apiVersion: "incus-ops.io/v1alpha1", kind: "Instance", metadata: {name: "workload"}, spec: {
		  incus: {type: "container"}, dependsOn: [{kind: "StorageVolume", name: "ops-fixture", pool: "local"}],
		}}`,
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Decode("fixture", strings.NewReader(input)); err == nil {
				t.Fatal("management namespace accepted in a workload manifest")
			}
		})
	}
}

func TestManagementUpgradeRequiresSharedDigestChange(t *testing.T) {
	set := Set{Project: &Project{Metadata: Metadata{Name: "monitoring"}},
		IncusOps: &IncusOps{Metadata: Metadata{Name: "incus-ops", Project: "monitoring"},
			Spec: IncusOpsSpec{ReconcilerRef: NamedReference{Name: "reconciler"}, BrokerRef: NamedReference{Name: "broker"}}}}
	architecture := "x86_64"
	oldSource := OCIImageSource{Registry: "https://ghcr.io", Repository: "example/release", Digest: "sha256:" + strings.Repeat("a", 64)}
	for _, name := range []string{"reconciler", "broker"} {
		set.Instances = append(set.Instances, Instance{Metadata: Metadata{Name: name, Project: "monitoring"},
			Spec: InstanceSpec{Incus: InstanceFields{Architecture: &architecture}, Source: &ImageSourceSpec{OCI: &oldSource}}})
	}
	next := set
	next.Instances = slices.Clone(set.Instances)
	newSource := oldSource
	newSource.Digest = "sha256:" + strings.Repeat("b", 64)
	next.Instances[0].Spec.Source = &ImageSourceSpec{OCI: &newSource}
	if _, err := next.ManagementUpgrade(set); err == nil {
		t.Fatal("one-sided digest change admitted as a management upgrade")
	}
	next.Instances[1].Spec.Source = &ImageSourceSpec{OCI: &newSource}
	if upgrade, err := next.ManagementUpgrade(set); err != nil || upgrade.Source.OCI.Digest != newSource.Digest {
		t.Fatalf("coordinated digest change rejected: %v", err)
	}
	if next.Instances[0].Spec.Source.OCI.Digest == oldSource.Digest {
		t.Fatal("management upgrade mutated the candidate")
	}
	newArchitecture := "aarch64"
	next.Instances[0].Spec.Incus.Architecture = &newArchitecture
	next.Instances[1].Spec.Incus.Architecture = &newArchitecture
	if _, err := next.ManagementUpgrade(set); err == nil {
		t.Fatal("architecture change admitted as a digest upgrade")
	}
}

func TestManagementTransitionAcceptsRoleSettings(t *testing.T) {
	architecture := "x86_64"
	source := OCIImageSource{Registry: "https://ghcr.io", Repository: "example/release", Digest: "sha256:" + strings.Repeat("a", 64)}
	role := func(name, network string, config map[string]string) Instance {
		return Instance{Metadata: Metadata{Name: name, Project: "monitoring"}, Spec: InstanceSpec{
			Incus:      InstanceFields{Architecture: &architecture, Config: &config},
			Source:     &ImageSourceSpec{OCI: &source},
			NetworkRef: &NetworkReference{Kind: "Network", Name: network},
		}}
	}
	build := func(network string, config map[string]string) Set {
		set := Set{Project: &Project{Metadata: Metadata{Name: "monitoring"}},
			IncusOps: &IncusOps{Metadata: Metadata{Name: "incus-ops", Project: "monitoring"},
				Spec: IncusOpsSpec{ReconcilerRef: NamedReference{Name: "reconciler"}, BrokerRef: NamedReference{Name: "broker"}}}}
		for _, name := range []string{"bridge", "overlay"} {
			set.Networks = append(set.Networks, Network{Metadata: Metadata{Name: name, Project: "default"}, Spec: NetworkSpec{Type: "bridge", Existing: true}})
		}
		for _, name := range []string{"reconciler", "broker"} {
			set.Instances = append(set.Instances, role(name, network, maps.Clone(config)))
		}
		return set
	}
	previous := build("bridge", map[string]string{"boot.autostart": "false", "oci.entrypoint": "/ko-app/incus-ops run"})

	next := build("overlay", map[string]string{"boot.autostart": "true", "limits.cpu": "2", "oci.entrypoint": "/ko-app/incus-ops run"})
	transition, err := next.ManagementTransition(previous)
	if err != nil {
		t.Fatalf("network and autostart change rejected: %v", err)
	}
	if transition.ImageChanged || transition.From["broker"].Network != "bridge" || transition.To["broker"].Network != "overlay" ||
		transition.To["reconciler"].Config["boot.autostart"] != "true" || transition.To["reconciler"].Config["limits.cpu"] != "2" ||
		transition.From["reconciler"].Config["limits.cpu"] != "" {
		t.Fatalf("unexpected transition %+v", transition)
	}
	if (*next.Instances[0].Spec.Incus.Config)["boot.autostart"] != "true" || next.Instances[0].Spec.NetworkRef.Name != "overlay" {
		t.Fatal("transition mutated the candidate")
	}
	if _, err := next.ManagementUpgrade(previous); err == nil {
		t.Fatal("settings change admitted as a digest-only upgrade")
	}

	if _, err := previous.ManagementTransition(previous); err == nil {
		t.Fatal("unchanged roles admitted as a handoff")
	}
	entrypoint := build("bridge", map[string]string{"boot.autostart": "false", "oci.entrypoint": "/ko-app/incus-ops other"})
	if _, err := entrypoint.ManagementTransition(previous); err == nil {
		t.Fatal("non-handoff configuration change admitted")
	}
	security := build("overlay", map[string]string{"boot.autostart": "false", "oci.entrypoint": "/ko-app/incus-ops run", "security.privileged": "true"})
	if _, err := security.ManagementTransition(previous); err == nil {
		t.Fatal("security configuration change admitted")
	}
	detached := build("bridge", map[string]string{"boot.autostart": "true", "oci.entrypoint": "/ko-app/incus-ops run"})
	for i := range detached.Instances {
		detached.Instances[i].Spec.NetworkRef = nil
	}
	if _, err := detached.ManagementTransition(previous); err == nil {
		t.Fatal("removed network reference admitted")
	}
	changedNetwork := build("overlay", map[string]string{"boot.autostart": "false", "oci.entrypoint": "/ko-app/incus-ops run"})
	changedNetwork.Networks[1].Spec.Type = "ovn"
	if _, err := changedNetwork.ManagementTransition(previous); err != nil {
		t.Fatalf("network spec outside the previous role networks should not block: %v", err)
	}
}

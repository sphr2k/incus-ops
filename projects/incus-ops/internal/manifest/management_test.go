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
	set := Set{IncusOps: &IncusOps{Metadata: Metadata{Name: "incus-ops", Project: "monitoring"},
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
		set := Set{IncusOps: &IncusOps{Metadata: Metadata{Name: "incus-ops", Project: "monitoring"},
			Spec: IncusOpsSpec{ReconcilerRef: NamedReference{Name: "reconciler"}, BrokerRef: NamedReference{Name: "broker"}}}}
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
}

func TestManagementTransitionAcceptsMetricsConsumerChange(t *testing.T) {
	architecture := "x86_64"
	source := OCIImageSource{Registry: "https://ghcr.io", Repository: "example/release", Digest: "sha256:" + strings.Repeat("a", 64)}
	role := func(name string, config map[string]string) Instance {
		return Instance{Metadata: Metadata{Name: name, Project: "monitoring"}, Spec: InstanceSpec{
			Incus:      InstanceFields{Architecture: &architecture, Config: &config},
			Source:     &ImageSourceSpec{OCI: &source},
			NetworkRef: &NetworkReference{Kind: "Network", Name: "bridge"},
		}}
	}
	build := func(consumer string, config map[string]string) Set {
		spec := IncusOpsSpec{ReconcilerRef: NamedReference{Name: "reconciler"}, BrokerRef: NamedReference{Name: "broker"}}
		if consumer != "" {
			spec.MetricsConsumer = &NamedReference{Name: consumer}
		}
		set := Set{IncusOps: &IncusOps{Metadata: Metadata{Name: "incus-ops", Project: "monitoring"}, Spec: spec}}
		set.Instances = []Instance{role("reconciler", maps.Clone(config)), role("broker", maps.Clone(config))}
		return set
	}
	config := map[string]string{"boot.autostart": "false", "oci.entrypoint": "/ko-app/incus-ops run"}
	previous := build("", config)

	added := build("exporter", config)
	transition, err := added.ManagementTransition(previous)
	if err != nil {
		t.Fatalf("metrics consumer added: %v", err)
	}
	if transition.ImageChanged || transition.From["reconciler"].MetricsConsumer != "" ||
		transition.To["reconciler"].MetricsConsumer != "exporter" || transition.To["broker"].MetricsConsumer != "" {
		t.Fatalf("unexpected transition %+v", transition)
	}
	if transition, err := previous.ManagementTransition(added); err != nil ||
		transition.From["reconciler"].MetricsConsumer != "exporter" || transition.To["reconciler"].MetricsConsumer != "" {
		t.Fatalf("metrics consumer removal rejected: %v", err)
	}
	if transition, err := build("other", config).ManagementTransition(added); err != nil ||
		transition.From["reconciler"].MetricsConsumer != "exporter" || transition.To["reconciler"].MetricsConsumer != "other" {
		t.Fatalf("metrics consumer replacement rejected: %v", err)
	}
	if _, err := previous.ManagementTransition(previous); err == nil {
		t.Fatal("unchanged metrics consumer admitted as a handoff")
	}

	security := build("exporter", map[string]string{"boot.autostart": "false", "oci.entrypoint": "/ko-app/incus-ops run", "security.privileged": "true"})
	if _, err := security.ManagementTransition(previous); err == nil {
		t.Fatal("metrics consumer change admitted together with a security configuration change")
	}
	entrypoint := build("exporter", map[string]string{"boot.autostart": "false", "oci.entrypoint": "/ko-app/incus-ops other"})
	if _, err := entrypoint.ManagementTransition(previous); err == nil {
		t.Fatal("metrics consumer change admitted together with an entrypoint change")
	}
}

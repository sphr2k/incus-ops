package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

func TestStatusExportDirectoryAndSanitizedEffectiveFields(t *testing.T) {
	parent := t.TempDir()
	if err := os.WriteFile(filepath.Join(parent, "bootstrap-handoff"), []byte("restricted"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := openStatusDirectory(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if _, err := root.ReadFile("../bootstrap-handoff"); err == nil {
		t.Fatal("status-only tree could read its parent")
	}
	unsafe := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(unsafe, "status")); err != nil {
		t.Fatal(err)
	}
	if root, err := openStatusDirectory(unsafe); err == nil {
		_ = root.Close()
		t.Fatal("status publisher followed a symlink")
	}
	config := map[string]string{
		"oci.entrypoint":      "/bin/app --credential fixture-private",
		"limits.cpu":          "fixture-private",
		"boot.autostart":      "false",
		"security.secureboot": "true",
	}
	n := node{instance: &manifest.Instance{Spec: manifest.InstanceSpec{
		Incus:      manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &config},
		PowerState: "Running", RootLifecycle: "Persistent",
	}}}
	raw, err := json.Marshal(sanitizedDesired(n))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "fixture-private") || strings.Contains(string(raw), "entrypoint") ||
		!strings.Contains(string(raw), "\"boot.autostart\":\"false\"") || !strings.Contains(string(raw), "\"powerState\":\"Running\"") {
		t.Fatalf("unexpected status JSON: %s", raw)
	}
}

func TestDeploymentDiffReportsLocalFieldOwnership(t *testing.T) {
	marker := journal.Marker{Controller: uuid.New(), Source: uuid.New(), Resource: uuid.New(), Desired: journal.Hash([]byte("fixture"))}
	config := map[string]string{"limits.cpu": "1"}
	target := node{instance: &manifest.Instance{Spec: manifest.InstanceSpec{
		Incus: manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &config}, PowerState: "Unmanaged",
	}}}
	live := &api.Instance{Type: string(api.InstanceTypeContainer), StatusCode: api.Running}
	live.Config = marker.Values()
	live.Config["limits.cpu"], live.Config["volatile.test"] = "1", "fixture-native-value"
	entry := journal.Entry{Applied: &journal.Applied{Marker: marker,
		OwnedFields: []ownership.Field{{Kind: ownership.Config, Name: "limits.cpu"}}}}
	publisher := &statusPublisher{runtime: &Runtime{allowPower: true}}
	if diff := publisher.instanceDiff(t.Context(), target, entry, live, false); diff.State != "InSync" {
		t.Fatalf("native runtime field became drift: %+v", diff)
	}
	live.Config["user.local"] = "fixture-local-value"
	if diff := publisher.instanceDiff(t.Context(), target, entry, live, false); diff.State != "Drifted" ||
		len(diff.Fields) != 1 || diff.Fields[0] != "config" {
		t.Fatalf("omitted local configuration drift was not reported: %+v", diff)
	}
	if diff := publisher.instanceDiff(t.Context(), target, entry, nil, false); diff.State != "Missing" {
		t.Fatalf("missing instance became drift: %+v", diff)
	}
	if diff := publisher.instanceDiff(t.Context(), target, journal.Entry{}, live, false); diff.State != "Blocked" ||
		diff.Reason != "ownership_conflict" {
		t.Fatalf("unknown ownership became writable drift: %+v", diff)
	}
}

func TestDeploymentDiffUsesConfigurationStopPolicy(t *testing.T) {
	const file = "ops-file-example"
	marker := journal.Marker{Controller: uuid.New(), Source: uuid.New(), Resource: uuid.New(), Desired: journal.Hash([]byte("fixture"))}
	entry := journal.Entry{Applied: &journal.Applied{Marker: marker,
		OwnedFields: []ownership.Field{{Kind: ownership.Device, Name: file}},
	}}
	live := &api.Instance{Type: string(api.InstanceTypeContainer), StatusCode: api.Running}
	live.Config = marker.Values()
	live.Devices = api.DevicesMap{file: {"type": "disk", "path": "/etc/config", "source": "before"}}
	devices := map[string]map[string]string{file: {"type": "disk", "path": "/etc/config", "source": "after"}}
	target := node{instance: &manifest.Instance{Spec: manifest.InstanceSpec{
		Incus: manifest.InstanceFields{Type: api.InstanceTypeContainer, Devices: &devices}, PowerState: "Running",
	}}}
	publisher := &statusPublisher{runtime: &Runtime{allowPower: true}}
	if diff := publisher.instanceDiff(t.Context(), target, entry, live, false); diff.State != "Blocked" ||
		diff.Reason != "file_update_pending" || !slices.Equal(diff.Fields, []string{"devices"}) {
		t.Fatalf("stop without authorization: %+v", diff)
	}
	allowRestart := true
	target.instance.Spec.AllowRestart = &allowRestart
	if diff := publisher.instanceDiff(t.Context(), target, entry, live, false); diff.State != "Drifted" ||
		diff.Reason != "authorized_configuration_stop" || !slices.Equal(diff.Fields, []string{"devices"}) {
		t.Fatalf("authorized stop: %+v", diff)
	}
	publisher.runtime.allowPower = false
	if diff := publisher.instanceDiff(t.Context(), target, entry, live, false); diff.State != "Blocked" || diff.Reason != "file_update_pending" {
		t.Fatalf("stop with controller power disabled: %+v", diff)
	}
}

func TestDeploymentDiffBlocksAManualRootImageChange(t *testing.T) {
	marker := journal.Marker{Controller: uuid.New(), Source: uuid.New(), Resource: uuid.New(), Desired: journal.Hash([]byte("fixture"))}
	entry := journal.Entry{Applied: &journal.Applied{Marker: marker, RootSource: journal.Hash([]byte("old image"))}}
	live := &api.Instance{Type: string(api.InstanceTypeContainer), StatusCode: api.Running}
	live.Config = marker.Values()
	target := node{instance: &manifest.Instance{Spec: manifest.InstanceSpec{
		Incus:      manifest.InstanceFields{Source: &manifest.ImageSource{Type: "image", Fingerprint: strings.Repeat("a", 64)}},
		PowerState: "Running", UpdatePolicy: "Manual", RootLifecycle: "Persistent",
	}}}
	publisher := &statusPublisher{runtime: &Runtime{allowPower: true}}
	if diff := publisher.instanceDiff(t.Context(), target, entry, live, false); diff.State != "Blocked" ||
		diff.Reason != "image_update_pending" || !slices.Equal(diff.Fields, []string{"source"}) {
		t.Fatalf("manual root image change: %+v", diff)
	}
}

func TestStatusConsumerProjectionOnlyMountsSanitizedSubtree(t *testing.T) {
	const project = "example"
	root := map[string]map[string]string{"root": {"type": "disk", "path": "/", "pool": "example-pool"}}
	instance := func(name string) manifest.Instance {
		return manifest.Instance{
			Metadata: manifest.Metadata{Name: name, Project: project},
			Spec: manifest.InstanceSpec{
				Incus: manifest.InstanceFields{Type: api.InstanceTypeContainer, Devices: &root},
			},
		}
	}
	set := manifest.Set{
		Instances: []manifest.Instance{instance("reader"), instance("other")},
		Providers: []manifest.SecretProvider{{
			Metadata: manifest.Metadata{Name: "fixture-input-provider", Project: project},
			Spec: manifest.SecretProviderSpec{Type: "localFile",
				LocalFile: &manifest.LocalFileSpec{Volume: "fixture-inputs", Directory: "management"}},
		}},
		IncusOps: &manifest.IncusOps{
			Metadata: manifest.Metadata{Name: "example", Project: project},
			Spec: manifest.IncusOpsSpec{
				ReconcilerRef:  manifest.NamedReference{Name: "fixture-reconciler"},
				BrokerRef:      manifest.NamedReference{Name: "fixture-broker"},
				StatusConsumer: &manifest.NamedReference{Name: "reader"},
				Credentials: &manifest.ManagementCredentials{
					IncusClientCertificate: manifest.DirectSecretRef{Provider: "fixture-input-provider", Key: "client.crt"},
					IncusClientKey:         manifest.DirectSecretRef{Provider: "fixture-input-provider", Key: "client.key"},
				},
			},
		},
	}
	layout := reconcile.LaunchConfig{Pool: "example-pool"}
	graph, err := compileGraph(set, project, []string{layout.Pool}, layout)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		mounted bool
	}{{"reader", true}, {"other", false}} {
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: project, Name: test.name}
		got := (*graph.nodes[nativeID(key)].instance.Spec.Incus.Devices)[manifest.DeploymentStatusDevice]
		if test.mounted {
			if got["readonly"] != "true" || got["required"] != "true" || got["pool"] != layout.Pool ||
				got["source"] != "ops-bootstrap-state/status" || got["path"] != "/ops-deployment-status" {
				t.Fatalf("status consumer mount = %+v", got)
			}
		} else if got != nil {
			t.Fatalf("other workload unexpectedly received status mount: %+v", got)
		}
	}
	if len(root) != 1 {
		t.Fatal("status projection mutated the shared accepted manifest")
	}
}

func TestBootAutostartDefaultsGraphStatusAndSnapshotRoundtrip(t *testing.T) {
	const project = "example"
	digest := strings.Repeat("a", 64)
	manifests := `
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: reconcile-files}
spec:
  type: localFile
  localFile: {volume: ops-reconcile-keys, directory: keys}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: broker-tokens}
spec:
  type: localFile
  localFile: {volume: ops-broker-tokens, directory: tokens}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: doppler}
spec:
  type: doppler
  doppler: {project: fixture, config: dev, tokenRef: {provider: broker-tokens, key: doppler.token}}
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: {name: bound-cfg}
spec:
  env:
    API_KEY: {valueFrom: {secretRef: {provider: doppler, key: API_KEY}}}
---
apiVersion: incus-ops.io/v1alpha1
kind: IncusOps
metadata: {name: incus-ops}
spec:
  reconcilerRef: {name: incus-ops-reconcile}
  brokerRef: {name: incus-ops-broker}
  brokerProviders: [doppler]
  credentials:
    incusClientCertificate: {provider: reconcile-files, key: incus-client.crt}
    incusClientKey: {provider: reconcile-files, key: incus-client.key}
    gitToken: {provider: reconcile-files, key: git-token}
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: incus-ops-reconcile}
spec:
  source:
    oci: {registry: "https://ghcr.io", repository: "sphr2k/incus-ops", digest: "sha256:` + digest + `"}
  networkRef: {kind: Network, name: mgmt-net}
  storagePool: local
  powerState: Running
  incus:
    type: container
    architecture: x86_64
    config:
      oci.entrypoint: /ko-app/incus-ops reconcile run
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: incus-ops-broker}
spec:
  source:
    oci: {registry: "https://ghcr.io", repository: "sphr2k/incus-ops", digest: "sha256:` + digest + `"}
  networkRef: {kind: Network, name: mgmt-net}
  storagePool: local
  powerState: Running
  incus:
    type: container
    architecture: x86_64
    config:
      oci.entrypoint: /ko-app/incus-ops broker run
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: unbound-v2}
spec:
  incus: {type: container}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: unmanaged-v2}
spec:
  powerState: Unmanaged
  incus: {type: container}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: stopped-v2}
spec:
  powerState: Stopped
  incus: {type: container}
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: unmanaged-v1}
spec:
  incus: {type: container}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: secret-bound}
spec:
  configurationRefs: [{name: bound-cfg}]
  incus:
    type: container
    source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo/app@sha256:` + digest + `"}
`
	set, err := manifest.Decode(project, strings.NewReader(manifests))
	if err != nil {
		t.Fatal(err)
	}
	mgmtID, err := set.ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	binding := journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}
	store, err := journal.Initialize(ctx, filepath.Join(t.TempDir(), "journal"), binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if _, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), set, nil); err != nil {
		t.Fatal(err)
	}
	_, rawSnapshot, err := store.ActiveSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := manifest.DecodeSnapshot(rawSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	g, err := compileGraph(restored, project, []string{"local"}, reconcile.LaunchConfig{})
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"incus-ops-reconcile": "true",
		"incus-ops-broker":    "true",
		"unbound-v2":          "true",
		"unmanaged-v2":        "",
		"stopped-v2":          "false",
		"unmanaged-v1":        "",
		"secret-bound":        "false",
	}
	for name, wantVal := range want {
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: project, Name: name}
		n, ok := g.nodes[nativeID(key)]
		if !ok || n.instance == nil {
			t.Fatalf("missing graph node for %s", name)
		}
		var cfgVal string
		if n.instance.Spec.Incus.Config != nil {
			cfgVal = (*n.instance.Spec.Incus.Config)["boot.autostart"]
		}
		if cfgVal != wantVal {
			t.Fatalf("%s: graph config boot.autostart = %q, want %q", name, cfgVal, wantVal)
		}
		desired := sanitizedDesired(n)
		if desired.Config["boot.autostart"] != wantVal {
			t.Fatalf("%s: sanitizedDesired boot.autostart = %q, want %q", name, desired.Config["boot.autostart"], wantVal)
		}
	}

	reconcilerNode := g.nodes[nativeID(manifest.Identity{Kind: manifest.InstanceKind, Project: project, Name: "incus-ops-reconcile"})]
	publisher := &statusPublisher{
		binding: binding,
		runtime: &Runtime{source: &sourceController{managementIdentity: mgmtID}},
	}
	live := &api.Instance{
		Name: "incus-ops-reconcile", Project: project, Type: string(api.InstanceTypeContainer), StatusCode: api.Running,
		InstancePut: api.InstancePut{Config: map[string]string{
			incusapi.BootstrapOwnerKey:    binding.Controller.String(),
			incusapi.BootstrapIdentityKey: mgmtID,
			"boot.autostart":              "false",
		}},
	}
	diff := publisher.instanceDiff(t.Context(), reconcilerNode, journal.Entry{}, live, true)
	if diff.State != "Drifted" || !slices.Equal(diff.Fields, []string{"config.boot.autostart", "config.boot.autorestart"}) {
		t.Fatalf("expected management drift on boot.autostart and boot.autorestart, got %+v", diff)
	}
	live.Config["boot.autostart"], live.Config["boot.autorestart"] = "true", "true"
	diff = publisher.instanceDiff(t.Context(), reconcilerNode, journal.Entry{}, live, true)
	if diff.State != "InSync" {
		t.Fatalf("expected management InSync with derived boot keys, got %+v", diff)
	}
}

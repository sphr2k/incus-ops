package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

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

func TestDeploymentDiffRespectsFieldOwnership(t *testing.T) {
	marker := journal.Marker{Controller: uuid.New(), Source: uuid.New(), Resource: uuid.New(), Desired: journal.Hash([]byte("fixture"))}
	config := map[string]string{"limits.cpu": "1"}
	target := node{instance: &manifest.Instance{Spec: manifest.InstanceSpec{
		Incus: manifest.InstanceFields{Type: api.InstanceTypeContainer, Config: &config}, PowerState: "Unmanaged",
	}}}
	live := &api.Instance{Type: string(api.InstanceTypeContainer), StatusCode: api.Running}
	live.Config = marker.Values()
	live.Config["limits.cpu"], live.Config["environment.TOKEN"] = "1", "fixture-external-value"
	entry := journal.Entry{Applied: &journal.Applied{Marker: marker,
		OwnedFields: []ownership.Field{{Kind: ownership.Config, Name: "limits.cpu"}}}}
	publisher := &statusPublisher{}
	if diff := publisher.instanceDiff(target, entry, live, false); diff.State != "InSync" {
		t.Fatalf("unowned native field became drift: %+v", diff)
	}
	live.Config["limits.cpu"] = "2"
	if diff := publisher.instanceDiff(target, entry, live, false); diff.State != "Drifted" ||
		len(diff.Fields) != 1 || diff.Fields[0] != "config" {
		t.Fatalf("owned configuration drift was not reported: %+v", diff)
	}
	if diff := publisher.instanceDiff(target, entry, nil, false); diff.State != "Missing" {
		t.Fatalf("missing instance became drift: %+v", diff)
	}
	if diff := publisher.instanceDiff(target, journal.Entry{}, live, false); diff.State != "Blocked" ||
		diff.Reason != "ownership_conflict" {
		t.Fatalf("unknown ownership became writable drift: %+v", diff)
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
		Secrets: []manifest.Secret{{
			Metadata: manifest.Metadata{Name: "fixture-client", Project: project},
			Spec: manifest.SecretSpec{Provider: "fixture-input-provider", Type: "Workload",
				Keys: map[string]manifest.SecretOutput{"cert": {Key: "client.crt"}, "key": {Key: "client.key"}}},
		}},
		IncusOps: &manifest.IncusOps{
			Metadata: manifest.Metadata{Name: "example", Project: project},
			Spec: manifest.IncusOpsSpec{
				ReconcilerRef:  manifest.NamedReference{Name: "fixture-reconciler"},
				BrokerRef:      manifest.NamedReference{Name: "fixture-broker"},
				StatusConsumer: &manifest.NamedReference{Name: "reader"},
				Credentials: manifest.ManagementCredentials{
					IncusClientCertificate: manifest.SecretReference{Name: "fixture-client", Key: "cert"},
					IncusClientKey:         manifest.SecretReference{Name: "fixture-client", Key: "key"},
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

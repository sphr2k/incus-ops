package engine

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/logging"
	"github.com/sphr2k/incus-ops/internal/management"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

// The log level is a process setting. Enabling debug through the environment
// of a running management role must neither change the management identity
// nor make the role look drifted, foreign or blocked (see #426/#427).
func TestLogLevelStaysOutOfManagementIdentity(t *testing.T) {
	yaml := managementManifestYAML(strings.Repeat("a", 64), false)
	set, identity := decodeManagementFixture(t, yaml)
	// Guard: the identity is a digest of the authored manifests only and
	// must never start reading the process environment.
	t.Setenv(logging.EnvLevel, "debug")
	if again, err := set.ManagementIdentity(); err != nil || again != identity {
		t.Fatalf("log level changed the management identity: %s -> %s (%v)", identity, again, err)
	}
	reloaded, err := manifest.Decode("test", strings.NewReader(yaml))
	if err != nil {
		t.Fatal(err)
	}
	if again, err := reloaded.ManagementIdentity(); err != nil || again != identity {
		t.Fatalf("log level changed the decoded management identity: %s -> %s (%v)", identity, again, err)
	}

	g, err := compileGraph(set, "test", []string{"local"}, reconcile.LaunchConfig{})
	if err != nil {
		t.Fatal(err)
	}
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "test", Name: "reconciler"}
	n, ok := g.nodes[nativeID(key)]
	if !ok || !g.managementRole(key) {
		t.Fatal("fixture reconciler is not a management role")
	}
	owner := uuid.New()
	live := &api.Instance{
		Name: "reconciler", Project: "test", Type: string(api.InstanceTypeContainer), StatusCode: api.Running,
		InstancePut: api.InstancePut{Config: map[string]string{
			incusapi.BootstrapOwnerKey:        owner.String(),
			incusapi.BootstrapIdentityKey:     identity,
			"image.type":                      "oci",
			"volatile.base_image":             strings.Repeat("c", 64),
			"environment." + logging.EnvLevel: "debug",
		}},
	}
	for key, value := range *n.instance.Spec.Incus.Config {
		if _, set := live.Config[key]; !set {
			live.Config[key] = value
		}
	}
	q := &workQueue{controller: owner, managementIdentity: identity}
	if !q.managementRole(key).Runtime(live, n.instance.Spec.Incus.Config).Ready() {
		t.Fatal("debug log level made the running role unready")
	}
	if changes := ownership.InstanceLimitChanges(live.Config, n.instance.Spec.Incus.Config); len(changes) != 0 {
		t.Fatalf("debug log level produced management changes: %v", changes)
	}
	if role := management.RoleObservation(live, "reconciler", "reconciler", "test", owner, identity); role.State != api.Running.String() {
		t.Fatalf("debug log level made the role unobservable: %+v", role)
	}
	publisher := &statusPublisher{binding: journal.Binding{Controller: owner}, runtime: &Runtime{source: &sourceController{managementIdentity: identity}}}
	if diff := publisher.instanceDiff(t.Context(), n, journal.Entry{}, live, true); diff.State != "InSync" {
		t.Fatalf("debug log level reported management drift: %+v", diff)
	}
}

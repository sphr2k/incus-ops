package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/brokercontrol/brokertest"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

var clusterDeployment = uuid.MustParse("dddddddd-0000-4000-8000-000000000001")

const clusterConfigJSON = `{
  "standaloneMember": "node-a",
  "members": [
    {"name": "node-a", "enrollment": "aaaaaaaa-0000-4000-8000-000000000001", "pools": ["local"],
     "broker": {"origin": "https://192.0.2.10:7443", "epoch": "eeeeeeee-0000-4000-8000-00000000000a",
                "pins": ["1111111111111111111111111111111111111111111111111111111111111111"]}},
    {"name": "node-b", "enrollment": "bbbbbbbb-0000-4000-8000-000000000002", "pools": ["local", "fast"],
     "broker": {"origin": "https://192.0.2.11:7443", "epoch": "eeeeeeee-0000-4000-8000-00000000000b",
                "pins": ["2222222222222222222222222222222222222222222222222222222222222222"]}}
  ]
}`

func parsedClusterConfig(t *testing.T) *ClusterConfig {
	t.Helper()
	cfg, err := ParseClusterConfig(strings.NewReader(clusterConfigJSON), clusterDeployment)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestParseClusterConfigBindsOneBrokerPerEnrollmentToTheDeployment(t *testing.T) {
	cfg := parsedClusterConfig(t)
	if cfg.StandaloneMember != "node-a" || len(cfg.Members) != 2 {
		t.Fatalf("unexpected enrollment: %+v", cfg)
	}
	peers := cfg.Peers()
	for i, member := range cfg.Members {
		if peers[i].Deployment != clusterDeployment || peers[i].Enrollment != member.Enrollment || peers[i].Epoch == uuid.Nil || len(peers[i].Pins) != 1 {
			t.Fatalf("broker peer of %s not bound to its enrollment: %+v", member.Name, peers[i])
		}
	}
	if names := cfg.MemberNames(); len(names) != 2 || names[0] != "node-a" || names[1] != "node-b" {
		t.Fatalf("member names: %v", names)
	}
}

func TestClusterConfigRejectsSharedOrMisboundEnrollments(t *testing.T) {
	cases := map[string]func(*ClusterConfig){
		"duplicate enrollment ID": func(c *ClusterConfig) {
			c.Members[1].Enrollment, c.Members[1].Broker.Enrollment = c.Members[0].Enrollment, c.Members[0].Enrollment
		},
		"duplicate member name":             func(c *ClusterConfig) { c.Members[1].Name = c.Members[0].Name },
		"pin shared between members":        func(c *ClusterConfig) { c.Members[1].Broker.Pins = c.Members[0].Broker.Pins },
		"broker of another enrollment":      func(c *ClusterConfig) { c.Members[1].Broker.Enrollment = c.Members[0].Enrollment },
		"broker of another deployment":      func(c *ClusterConfig) { c.Members[0].Broker.Deployment = uuid.New() },
		"epoch shared between brokers":      func(c *ClusterConfig) { c.Members[1].Broker.Epoch = c.Members[0].Broker.Epoch },
		"origin shared between brokers":     func(c *ClusterConfig) { c.Members[1].Broker.Origin = c.Members[0].Broker.Origin },
		"plain HTTP broker origin":          func(c *ClusterConfig) { c.Members[0].Broker.Origin = "http://192.0.2.10:7443" },
		"member without a broker pin":       func(c *ClusterConfig) { c.Members[0].Broker.Pins = nil },
		"member without approved pools":     func(c *ClusterConfig) { c.Members[0].Pools = nil },
		"duplicate approved pool":           func(c *ClusterConfig) { c.Members[1].Pools = []string{"local", "local"} },
		"standalone member is not enrolled": func(c *ClusterConfig) { c.StandaloneMember = "node-c" },
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := parsedClusterConfig(t)
			edit(cfg)
			if err := cfg.Validate(clusterDeployment); err == nil {
				t.Fatal("invalid enrollment accepted")
			}
		})
	}
	if err := parsedClusterConfig(t).Validate(uuid.Nil); err == nil {
		t.Fatal("enrollment accepted without a deployment")
	}
}

// unixOriginalJSON is the enrollment of a deployment whose original member
// keeps its broker on the Unix control socket: node-a declares no broker.
const unixOriginalJSON = `{
  "standaloneMember": "node-a",
  "members": [
    {"name": "node-a", "enrollment": "aaaaaaaa-0000-4000-8000-000000000001", "pools": ["local"]},
    {"name": "node-b", "enrollment": "bbbbbbbb-0000-4000-8000-000000000002", "pools": ["local"],
     "broker": {"origin": "https://192.0.2.11:7443", "epoch": "eeeeeeee-0000-4000-8000-00000000000b",
                "pins": ["2222222222222222222222222222222222222222222222222222222222222222"]}}
  ]
}`

func TestClusterConfigLetsOnlyThePrimaryUseManagedBrokerDiscovery(t *testing.T) {
	cfg, err := ParseClusterConfig(strings.NewReader(unixOriginalJSON), clusterDeployment)
	if err != nil {
		t.Fatalf("standalone member without a TCP broker refused: %v", err)
	}
	if peers := cfg.Peers(); len(peers) != 1 || peers[0].Enrollment != cfg.Members[1].Enrollment {
		t.Fatalf("TCP peers: %+v", peers)
	}
	other := strings.Replace(unixOriginalJSON, `"standaloneMember": "node-a"`, `"standaloneMember": "node-b"`, 1)
	if _, err := ParseClusterConfig(strings.NewReader(other), clusterDeployment); err == nil {
		t.Fatal("a member other than the standalone one accepted without a broker")
	}
	// The primary broker uses the pin discovered by its management runtime.
	managed := Config{Cluster: cfg, ControllerID: clusterDeployment, JournalPath: "unused", Apply: true,
		BrokerPolicy: primaryBrokerTestConfig(t, cfg)}
	if _, err := New(t.Context(), managed); err == nil || strings.Contains(err.Error(), "broker") {
		t.Fatalf("cluster mode with managed broker discovery refused for its broker: %v", err)
	}
	declared := parsedClusterConfig(t)
	managed.Cluster = declared
	if _, err := New(t.Context(), managed); err == nil || !strings.Contains(err.Error(), "epoch") {
		t.Fatalf("standalone member's declared broker epoch not checked against the policy epoch: %v", err)
	}
}

func primaryBrokerTestConfig(t *testing.T, cluster *ClusterConfig) BrokerPolicyConfig {
	t.Helper()
	scope := brokercontrol.Scope{Deployment: clusterDeployment, Member: cluster.PrimaryEnrollment()}
	_, trust := brokertest.PinnedTrust(t, scope)
	client, err := brokercontrol.NewTCPClientWithTrust("https://127.0.0.1:7443", trust)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return BrokerPolicyConfig{TCPClient: client, Epoch: uuid.New()}
}

func TestParseClusterConfigRejectsMalformedFiles(t *testing.T) {
	cases := map[string]string{
		"unknown field":         strings.Replace(clusterConfigJSON, `"standaloneMember"`, `"deployment": "x", "standaloneMember"`, 1),
		"trailing document":     clusterConfigJSON + `{}`,
		"non-canonical UUID":    strings.Replace(clusterConfigJSON, "aaaaaaaa-0000-4000-8000-000000000001", "AAAAAAAA-0000-4000-8000-000000000001", 1),
		"short certificate pin": strings.Replace(clusterConfigJSON, "1111111111111111111111111111111111111111111111111111111111111111", "1111", 1),
		"no members":            `{"members": []}`,
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseClusterConfig(strings.NewReader(input), clusterDeployment); err == nil {
				t.Fatal("malformed cluster config accepted")
			}
		})
	}
}

func TestNewAdmitsClusterApplyButRejectsUnroutedAdoption(t *testing.T) {
	cfg := Config{Cluster: parsedClusterConfig(t), ControllerID: clusterDeployment, JournalPath: "unused", Apply: true}
	if _, err := New(t.Context(), cfg); errors.Is(err, errClusterDispatcherUnavailable) {
		t.Fatalf("cluster apply refused although the queue routes by member: %v", err)
	}
	planned := cfg
	planned.Apply, planned.PlanAdoption = false, true
	if runtime, err := New(t.Context(), planned); runtime != nil || !errors.Is(err, errClusterDispatcherUnavailable) {
		t.Fatalf("cluster adoption accepted although it does not route by member: %v", err)
	}
	original := parsedClusterConfig(t)
	original.StandaloneMember = ""
	withoutOriginal := cfg
	withoutOriginal.Cluster, withoutOriginal.ManagementDir = original, "/unused"
	if runtime, err := New(t.Context(), withoutOriginal); runtime != nil || err == nil {
		t.Fatal("management accepted on a cluster without the member that inherited it")
	}
	cfg.Apply = false
	cfg.Incus.ClusterMember = "node-a"
	if runtime, err := New(t.Context(), cfg); runtime != nil || err == nil {
		t.Fatal("cluster enrollment accepted with a single-member scope")
	}
	cfg.Incus.ClusterMember = ""
	cfg.Cluster.Members[1].Broker.Pins = cfg.Cluster.Members[0].Broker.Pins
	if runtime, err := New(t.Context(), cfg); runtime != nil || err == nil {
		t.Fatal("invalid enrollment reached the runtime")
	}
}

// populatedStandaloneJournal writes a standalone journal with an accepted
// snapshot and an owned instance, as the running deployment has today.
func populatedStandaloneJournal(t *testing.T) (string, journal.Binding, manifest.Identity) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "journal")
	binding := journal.Binding{Controller: clusterDeployment, Server: uuid.New(), Source: uuid.New()}
	store, err := journal.Initialize(ctx, path, binding)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	set, err := manifest.Decode("lab", strings.NewReader(`{apiVersion: "incus-ops.io/v1alpha1", kind: Instance, metadata: {name: app}, spec: {incus: {type: container}}}`))
	if err != nil {
		t.Fatal(err)
	}
	revision, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), set, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "lab", Name: "app"}
	post := journal.Hash([]byte("post"))
	intent, err := store.Prepare(ctx, journal.Request{Key: key, Revision: revision, Action: journal.Create,
		Lifecycle: journal.Persistent, DesiredHash: journal.Hash([]byte("desired")), Postcondition: post})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Submit(ctx, key, intent.ID, func(context.Context, journal.Intent) (uuid.UUID, error) {
		return uuid.New(), nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.VerifyNative(ctx, key, intent.ID, intent.Marker, post, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if err := store.Commit(ctx, key, intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return path, binding, key
}

func TestRuntimeJournalWithoutClusterConfigOpensTheStandaloneJournalUnchanged(t *testing.T) {
	path, binding, key := populatedStandaloneJournal(t)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openJournal(t.Context(), Config{JournalPath: path}, binding)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := store.Get(t.Context(), key)
	if err != nil || entry.Applied == nil || entry.Applied.Member != "" {
		t.Fatalf("standalone record changed: %+v, %v", entry.Applied, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("standalone journal rewritten: %v", err)
	}
	if _, err := os.Stat(path + ".standalone"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("standalone open left a migration backup: %v", err)
	}
}

func TestRuntimeJournalWithClusterConfigMigratesTheStandaloneJournalToTheStandaloneMember(t *testing.T) {
	path, binding, key := populatedStandaloneJournal(t)
	cluster := parsedClusterConfig(t)
	store, err := openJournal(t.Context(), Config{JournalPath: path, Cluster: cluster}, binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	entry, err := store.Get(t.Context(), key)
	if err != nil || entry.Applied == nil || entry.Applied.Member != cluster.Members[0].Enrollment.String() {
		t.Fatalf("record not assigned to the standalone member: %+v, %v", entry.Applied, err)
	}
	if member, ok := store.EnrolledMember(cluster.Members[1].Enrollment); !ok || member.Name != "node-b" {
		t.Fatalf("added member not enrolled: %+v", member)
	}
}

func TestRuntimeJournalWithClusterConfigRequiresAnExplicitStandaloneMember(t *testing.T) {
	path, binding, _ := populatedStandaloneJournal(t)
	cluster := parsedClusterConfig(t)
	cluster.StandaloneMember = ""
	if _, err := openJournal(t.Context(), Config{JournalPath: path, Cluster: cluster}, binding); !errors.Is(err, journal.ErrClusterMigration) {
		t.Fatalf("standalone journal migrated without an explicit member: %v", err)
	}
	if store, err := journal.Open(t.Context(), path, binding); err != nil {
		t.Fatalf("standalone journal unusable: %v", err)
	} else {
		_ = store.Close()
	}
}

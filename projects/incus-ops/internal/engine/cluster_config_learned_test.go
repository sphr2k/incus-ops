package engine

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// learnedClusterConfigJSON is the operator's format when the reconciler runs
// the member brokers and learns their pins (ADR-042): the original member
// keeps its broker and has no broker block, the other member names its
// broker's origin and epoch only.
const learnedClusterConfigJSON = `{
  "standaloneMember": "node-a",
  "members": [
    {"name": "node-a", "enrollment": "aaaaaaaa-0000-4000-8000-000000000001", "pools": ["local"]},
    {"name": "node-b", "enrollment": "bbbbbbbb-0000-4000-8000-000000000002", "pools": ["local"],
     "broker": {"origin": "https://192.0.2.11:7443", "epoch": "eeeeeeee-0000-4000-8000-00000000000b"}}
  ]
}`

func TestLearnedClusterConfigNeedsNoPinsAndNoBrokerForTheOriginalMember(t *testing.T) {
	cfg, err := ParseClusterConfig(strings.NewReader(learnedClusterConfigJSON), clusterDeployment)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Members[0].hasTCPBroker() || !cfg.Members[1].hasTCPBroker() || cfg.Members[1].Broker.Deployment != clusterDeployment ||
		cfg.Members[1].Broker.Enrollment != cfg.Members[1].Enrollment || len(cfg.Members[1].Broker.Pins) != 0 {
		t.Fatalf("parsed enrollment: %+v", cfg.Members)
	}
	if peers := cfg.Peers(); len(peers) != 1 || peers[0].Enrollment != cfg.Members[1].Enrollment {
		t.Fatalf("broker peers: %+v", peers)
	}
	if err := cfg.ValidateMemberBrokers(clusterDeployment); err != nil {
		t.Fatalf("member broker validation: %v", err)
	}
	// Without member brokers the operator's pins stay required.
	if err := cfg.Validate(clusterDeployment); err == nil {
		t.Fatal("strict validation accepted a broker without pins")
	}
}

func TestMemberBrokerValidationRejectsOperatorPinsForTheBrokersItRuns(t *testing.T) {
	withPin := strings.Replace(learnedClusterConfigJSON, `"epoch": "eeeeeeee-0000-4000-8000-00000000000b"}`,
		`"epoch": "eeeeeeee-0000-4000-8000-00000000000b", "pins": ["`+strings.Repeat("ab", 32)+`"]}`, 1)
	cfg := mustParse(t, withPin)
	if len(cfg.Members[1].Broker.Pins) != 1 {
		t.Fatalf("pins were not parsed: %+v", cfg.Members[1].Broker)
	}
	if err := cfg.Validate(clusterDeployment); err != nil {
		t.Fatalf("operator-pinned brokers: %v", err)
	}
	if err := cfg.ValidateMemberBrokers(clusterDeployment); err == nil || !strings.Contains(err.Error(), "learns them") {
		t.Fatalf("a member broker pin from the operator was accepted: %v", err)
	}
	// Everything else stays strict: a shared origin, a bad epoch.
	for _, broken := range []string{
		strings.Replace(learnedClusterConfigJSON, `"https://192.0.2.11:7443"`, `"http://192.0.2.11:7443"`, 1),
		strings.Replace(learnedClusterConfigJSON, `"eeeeeeee-0000-4000-8000-00000000000b"`, `"not-a-uuid"`, 1),
		strings.Replace(learnedClusterConfigJSON, `"pools": ["local"],
     "broker"`, `"pools": [],
     "broker"`, 1),
	} {
		if _, err := ParseClusterConfig(strings.NewReader(broken), clusterDeployment); err == nil {
			t.Fatalf("a broken configuration was accepted: %s", broken)
		}
	}
}

func TestClusterConfigRequiresABrokerForEveryMemberButTheOriginal(t *testing.T) {
	withoutBroker := strings.Replace(learnedClusterConfigJSON, `,
     "broker": {"origin": "https://192.0.2.11:7443", "epoch": "eeeeeeee-0000-4000-8000-00000000000b"}`, "", 1)
	if _, err := ParseClusterConfig(strings.NewReader(withoutBroker), clusterDeployment); err == nil {
		t.Fatal("a non-original member without a broker was accepted")
	}
	noOriginal := strings.Replace(learnedClusterConfigJSON, `"standaloneMember": "node-a",`, "", 1)
	if _, err := ParseClusterConfig(strings.NewReader(noOriginal), clusterDeployment); err == nil {
		t.Fatal("a member without a broker was accepted without an original member")
	}
}

func TestNewValidatesPinsStrictlyUnlessItRunsMemberBrokers(t *testing.T) {
	cfg := Config{Cluster: mustParse(t, learnedClusterConfigJSON), ControllerID: clusterDeployment, JournalPath: "unused", Apply: true}
	if _, err := New(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "invalid cluster enrollment") {
		t.Fatalf("a runtime without member brokers accepted brokers without pins: %v", err)
	}
	cfg.ManagementIdentity = strings.Repeat("c", 64)
	cfg.Certificates.StorageDir = "/unused"
	cfg.BrokerPolicy = BrokerPolicyConfig{ControlDir: "/unused", Epoch: uuid.New()}
	cfg.Launch.Pool, cfg.Launch.Wrapper, cfg.Launch.Contracts, cfg.Launch.Sockets, cfg.Launch.ContractDir = "local", "w", "c", "s", "/unused"
	if !cfg.memberBrokers() {
		t.Fatal("configuration does not run member brokers")
	}
	if _, err := New(t.Context(), cfg); err != nil && strings.Contains(err.Error(), "invalid cluster enrollment") {
		t.Fatalf("a runtime that learns broker pins rejected the enrollment: %v", err)
	}
}

func mustParse(t *testing.T, input string) *ClusterConfig {
	t.Helper()
	cfg, err := ParseClusterConfig(strings.NewReader(input), clusterDeployment)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

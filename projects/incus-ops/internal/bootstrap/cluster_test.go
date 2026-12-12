package bootstrap

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestBootstrapWithClusterBlockStartsTheReconcilerInClusterMode(t *testing.T) {
	set := monitoringSnapshot(t)
	plan, err := set.PlanBootstrap(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []manifest.Instance{plan.Reconciler, plan.Broker} {
		role.Spec.Source.OCI.Digest = "sha256:" + strings.Repeat("a", 64)
	}
	cfg := Options{ClientCert: testInput(t, "synthetic-pem-data"), ClientKey: testInput(t, "synthetic-key-data"),
		BrokerTokens: map[string]string{"doppler": testInput(t, "synthetic-token")}, ClusterMember: "xps"}
	cfg.Git.TokenFile = testInput(t, "synthetic-git-token")
	standalone, err := makeLayout(set, plan, cfg)
	if err != nil {
		t.Fatal(err)
	}
	withCluster := func(original string, pools ...string) manifest.Set {
		incusOps := *set.IncusOps
		incusOps.Spec.Cluster = &manifest.ClusterSpec{StandaloneMember: original, Members: []manifest.ClusterMemberSpec{
			{Name: original, Pools: pools},
			{Name: "oci", Pools: []string{"local"}, Broker: &manifest.ClusterBrokerSpec{Address: "10.20.0.12:7443"}},
		}}
		clustered := set
		clustered.IncusOps = &incusOps
		return clustered
	}
	clustered := withCluster("xps", standalone.pool)
	l, err := makeLayout(clustered, plan, cfg)
	if err != nil {
		t.Fatal(err)
	}
	d := deployment{layout: l}
	d.commands(cfg, clustered, strings.Repeat("b", 64))
	argv, err := shellquote.Split(d.layout.roles[0].Config["oci.entrypoint"])
	if err != nil {
		t.Fatal(err)
	}
	entry := strings.Join(argv, " ")
	if !strings.Contains(entry, " -cluster-config /ops-handoff/"+manifest.ClusterConfigName+" ") || strings.Contains(entry, "-cluster-member") ||
		!strings.Contains(entry, " -bootstrap-state-dir /ops-handoff ") {
		t.Fatalf("reconciler does not start in cluster mode: %s", entry)
	}
	if strings.Contains(d.layout.roles[1].Config["oci.entrypoint"], "-cluster") {
		t.Fatal("the broker takes a cluster flag")
	}
	// The bootstrap status finds the cluster-mode reconciler of this
	// bootstrap on its member.
	owner, scope := uuid.New(), scopeOptions()
	scope.ClusterMember = "xps"
	source := []string{"/ko-app/incus-ops", "reconcile", "run", "-controller-id", owner.String(), "-project", "ops",
		"-url", scope.Git.URL, "-ref", scope.Git.Ref, "-path", scope.Git.Path, "-cluster-config", "/ops-handoff/" + manifest.ClusterConfigName}
	if !reconcilerSourceMatches(shellquote.Join(source...), scope, "ops", owner) {
		t.Fatal("the cluster-mode reconciler does not match its bootstrap")
	}

	for name, tc := range map[string]struct {
		set    manifest.Set
		member string
	}{
		"bootstrap on another member":  {withCluster("xps", standalone.pool), "oci"},
		"bootstrap without member":     {withCluster("xps", standalone.pool), ""},
		"management pool not approved": {withCluster("xps", standalone.pool+"-other"), "xps"},
	} {
		scoped := cfg
		scoped.ClusterMember = tc.member
		if _, err := makeLayout(tc.set, plan, scoped); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

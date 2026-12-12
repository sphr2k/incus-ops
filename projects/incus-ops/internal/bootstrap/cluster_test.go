package bootstrap

import (
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// clusterSnapshot is the monitoring example in cluster mode: the management
// declaration of examples/cluster and every workload placed on xps.
func clusterSnapshot(t *testing.T) manifest.Set {
	t.Helper()
	management, err := os.ReadFile("../../examples/cluster/management.yaml")
	if err != nil {
		t.Fatal(err)
	}
	place := func(doc, at string) string {
		if !strings.Contains(doc, at) {
			t.Fatalf("example lacks %q", at)
		}
		return strings.Replace(doc, at, at+"  placement: {member: xps}\n", 1)
	}
	return monitoringSnapshotWith(t, map[string]func(string) string{
		"management.yaml":      func(string) string { return string(management) },
		"victoriametrics.yaml": func(doc string) string { return place(doc, "  name: victoriametrics\nspec:\n") },
		"storage.yaml":         func(doc string) string { return place(doc, "  name: victoriametrics-data\nspec:\n") },
	})
}

func TestBootstrapStartsAClusterManifestInClusterMode(t *testing.T) {
	set := clusterSnapshot(t)
	if set.Cluster() == nil || set.Cluster().StandaloneMember != "xps" {
		t.Fatal("cluster example lost its declaration")
	}
	plan, err := set.PlanBootstrap(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []manifest.Instance{plan.Reconciler, plan.Broker} {
		role.Spec.Source.OCI.Digest = "sha256:" + strings.Repeat("a", 64)
	}
	cfg := Options{ClientCert: testInput(t, "synthetic-pem-data"), ClientKey: testInput(t, "synthetic-key-data"),
		BrokerTokens: map[string]string{"doppler": testInput(t, "synthetic-token")}}
	cfg.Git.TokenFile = testInput(t, "synthetic-git-token")
	cfg.Git.URL, cfg.Git.Ref, cfg.Git.Path = "https://git.example.test/ops.git", "refs/heads/main", "gitops"
	// The deployment is bootstrapped on its standalone member.
	if _, err := makeLayout(set, plan, cfg); err == nil || !strings.Contains(err.Error(), "--cluster-member xps") {
		t.Fatalf("cluster manifest bootstrapped without its standalone member: %v", err)
	}
	cfg.ClusterMember = "oci"
	if _, err := makeLayout(set, plan, cfg); err == nil {
		t.Fatal("cluster manifest bootstrapped on another member")
	}
	cfg.ClusterMember = "xps"
	unapproved := clusterSnapshot(t)
	unapproved.IncusOps.Spec.Cluster.Members[0].Pools = []string{"local"}
	if _, err := makeLayout(unapproved, plan, cfg); err == nil || !strings.Contains(err.Error(), "approved pool") {
		t.Fatalf("management pool outside the approved pools accepted: %v", err)
	}
	l, err := makeLayout(set, plan, cfg)
	if err != nil {
		t.Fatal(err)
	}
	d := deployment{layout: l}
	d.commands(cfg, set, strings.Repeat("b", 64))
	entry := d.layout.roles[0].Config["oci.entrypoint"]
	if !strings.Contains(entry, " -cluster-config /ops-handoff/"+manifest.ClusterConfigName+" ") || strings.Contains(entry, "-cluster-member") ||
		!strings.Contains(entry, " -bootstrap-state-dir /ops-handoff ") || !strings.HasSuffix(entry, "-credentials-dir "+credentialTarget) {
		t.Fatalf("reconciler does not start in cluster mode: %s", entry)
	}
	if strings.Contains(d.layout.roles[1].Config["oci.entrypoint"], "-cluster") {
		t.Fatal("the broker takes no cluster flag")
	}
	owner := uuid.New()
	entry = strings.Replace(entry, "-controller-id "+d.state.Owner.String(), "-controller-id "+owner.String(), 1)
	if !reconcilerSourceMatches(entry, cfg, set.Project.Metadata.Name, owner) {
		t.Fatal("bootstrap status does not recognize a cluster-mode reconciler")
	}
}

package management

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"slices"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// A reconciler bootstrapped on one cluster member runs with
// -cluster-member <name>. When the accepted revision declares
// IncusOps.spec.cluster, the handoff stages the declared enrollment as a
// file in the handoff directory and replaces that flag, in place, by
// -cluster-config <file>. The reconciler then migrates its journal on its
// first start. Like the credential cutover, the role hash is taken over the
// layout before the switch, so a staged plan identifies the reconciler on
// either side of it.
const (
	clusterMemberArg = "-cluster-member"
	clusterConfigArg = "-cluster-config"
	stateDirArg      = "-bootstrap-state-dir"
)

// desiredCluster returns the cluster declaration of the plan's snapshot, or
// nil for a standalone deployment.
func desiredCluster(p Plan) (*manifest.ClusterSpec, error) {
	set, err := manifest.DecodeSnapshot(p.Snapshot)
	if err != nil {
		return nil, errUpgrade
	}
	return set.Cluster(), nil
}

// clusterConfigPath is the staged enrollment file in the reconciler's
// handoff directory.
func clusterConfigPath(argv []string) (string, error) {
	i := slices.Index(argv, stateDirArg)
	if i < 3 || i+1 >= len(argv) || !path.IsAbs(argv[i+1]) || path.Clean(argv[i+1]) != argv[i+1] {
		return "", fmt.Errorf("%w: the reconciler has no absolute %s for the cluster config", errUpgrade, stateDirArg)
	}
	return path.Join(argv[i+1], manifest.ClusterConfigName), nil
}

// flagValue reports whether argv carries flag exactly once, after the mode,
// with value.
func flagValue(argv []string, flag, value string) (int, bool) {
	i := slices.Index(argv, flag)
	return i, i >= 3 && i+1 < len(argv) && argv[i+1] == value && !slices.Contains(argv[i+2:], flag)
}

// switchToCluster returns the reconciler argv in cluster mode. It is
// idempotent and leaves a standalone declaration unchanged.
func switchToCluster(argv []string, cluster *manifest.ClusterSpec) ([]string, error) {
	if cluster == nil {
		return argv, nil
	}
	file, err := clusterConfigPath(argv)
	if err != nil {
		return nil, err
	}
	if _, switched := flagValue(argv, clusterConfigArg, file); switched && !slices.Contains(argv, clusterMemberArg) {
		return argv, nil
	}
	i, scoped := flagValue(argv, clusterMemberArg, cluster.StandaloneMember)
	if !scoped || slices.Contains(argv, clusterConfigArg) {
		return nil, fmt.Errorf("%w: the reconciler does not run as %s %s, so it cannot switch to cluster mode",
			errUpgrade, clusterMemberArg, cluster.StandaloneMember)
	}
	argv = slices.Clone(argv)
	argv[i], argv[i+1] = clusterConfigArg, file
	return argv, nil
}

// beforeClusterSwitch is the inverse of switchToCluster and leaves an
// unswitched reconciler unchanged.
func beforeClusterSwitch(argv []string, cluster *manifest.ClusterSpec) []string {
	if cluster == nil || slices.Contains(argv, clusterMemberArg) {
		return argv
	}
	file, err := clusterConfigPath(argv)
	if err != nil {
		return argv
	}
	if i, switched := flagValue(argv, clusterConfigArg, file); switched {
		argv = slices.Clone(argv)
		argv[i], argv[i+1] = clusterMemberArg, cluster.StandaloneMember
	}
	return argv
}

// clusterSwitched verifies the switch on the live reconciler.
func clusterSwitched(live *api.Instance, cluster *manifest.ClusterSpec) bool {
	if cluster == nil {
		return true
	}
	argv, err := roleArgs(live, "reconcile")
	if err != nil {
		return false
	}
	want, err := switchToCluster(argv, cluster)
	return err == nil && slices.Equal(argv, want)
}

// checkCluster proves before fencing that the switch can complete: the
// reconciler runs scoped to the standalone member and can switch, both roles
// run on that member, every approved pool is a dir pool on its member, and
// the standalone member carries the declared enrollment marker. The runtime
// refuses to start in cluster mode otherwise, after both roles stopped.
func (c Coordinator) checkCluster(ctx context.Context, p Plan) error {
	cluster, err := desiredCluster(p)
	if err != nil || cluster == nil {
		return err
	}
	if _, err := cluster.ConfigFile(); err != nil {
		return fmt.Errorf("%w: cluster switch: render the cluster config: %v", errUpgrade, err)
	}
	for _, r := range p.roles() {
		live, _, err := c.Writer.GetInstance(ctx, r.name)
		if err != nil {
			return err
		}
		if live == nil || live.Location != cluster.StandaloneMember {
			return fmt.Errorf("%w: cluster switch: role %s does not run on the standalone member %s", errUpgrade, r.name, cluster.StandaloneMember)
		}
		if r.mode != "reconcile" {
			continue
		}
		argv, err := roleArgs(live, r.mode)
		if err != nil {
			return err
		}
		if _, err := switchToCluster(argv, cluster); err != nil {
			return fmt.Errorf("cluster switch: %w", err)
		}
		if c.Dir != "" {
			file, _ := clusterConfigPath(argv)
			if file != filepath.Join(c.Dir, manifest.ClusterConfigName) {
				return fmt.Errorf("%w: cluster switch: the reconciler reads its cluster config outside the handoff directory", errUpgrade)
			}
		}
	}
	for _, member := range cluster.Members {
		for _, name := range member.Pools {
			pool, _, err := c.Writer.GetPool(ctx, name)
			if err != nil {
				return fmt.Errorf("%w: cluster switch: pool %s of member %s: %v", errUpgrade, name, member.Name, err)
			}
			if pool == nil || pool.Driver != "dir" || !slices.Contains(pool.Locations, member.Name) {
				return fmt.Errorf("%w: cluster switch: pool %s is not a dir pool on member %s", errUpgrade, name, member.Name)
			}
		}
	}
	original := cluster.Member(cluster.StandaloneMember)
	marker, err := c.Writer.MemberEnrollment(ctx, original.Name)
	if err != nil {
		return fmt.Errorf("%w: cluster switch: read the enrollment marker of member %s: %v", errUpgrade, original.Name, err)
	}
	if marker != original.Enrollment {
		return fmt.Errorf("%w: cluster switch: member %s carries enrollment marker %q, the declaration %s",
			errUpgrade, original.Name, marker, original.Enrollment)
	}
	return nil
}

// stageClusterConfig writes the declared enrollment where the switched
// reconciler reads it. The rendering is deterministic, so a resumed worker
// writes the same bytes again.
func (w upgradeWorker) stageClusterConfig(cluster *manifest.ClusterSpec) error {
	data, err := cluster.ConfigFile()
	if err != nil {
		return errUpgrade
	}
	return policy.WriteFile(w.root, manifest.ClusterConfigName, data, 0600)
}

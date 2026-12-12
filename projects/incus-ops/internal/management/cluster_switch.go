package management

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// A reconciler bootstrapped on one cluster member runs with
// -cluster-member <name>. When the accepted revision declares
// IncusOps.spec.cluster, the handoff marks every declared member with its
// enrollment, stages the enrollment as a file in the handoff directory and
// replaces that flag, in place, by -cluster-config <file>. The reconciler
// then migrates its journal on its first start. Like the credential cutover,
// the role hash is taken over the layout before the switch, so a staged plan
// identifies the reconciler on either side of it.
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

// memberEnrollments resolves the enrollment of every declared member from
// its Incus marker. A declared enrollment must equal an existing marker.
// With create, an unmarked member is marked with its declared enrollment or
// a new one; without it, an unmarked member resolves to uuid.Nil.
func (c Coordinator) memberEnrollments(ctx context.Context, cluster *manifest.ClusterSpec, create bool) (map[string]uuid.UUID, error) {
	out := make(map[string]uuid.UUID, len(cluster.Members))
	seen := make(map[uuid.UUID]string, len(cluster.Members))
	for _, member := range cluster.Members {
		var want uuid.UUID
		if member.Enrollment != "" {
			want = uuid.MustParse(member.Enrollment)
		}
		id, err := c.Writer.EnsureMemberEnrollment(ctx, member.Name, want, create)
		if !create && errors.Is(err, incusapi.ErrMemberUnenrolled) {
			id, err = uuid.Nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%w: cluster switch: enrollment of member %s: %v", errUpgrade, member.Name, err)
		}
		if id != uuid.Nil {
			if other, dup := seen[id]; dup {
				return nil, fmt.Errorf("%w: cluster switch: members %s and %s carry the same enrollment", errUpgrade, other, member.Name)
			}
			seen[id] = member.Name
		}
		out[member.Name] = id
	}
	return out, nil
}

// clusterConfig renders the -cluster-config file under the given
// enrollments and proves that the target runtime accepts it.
func (c Coordinator) clusterConfig(cluster *manifest.ClusterSpec, enrollments map[string]uuid.UUID) ([]byte, error) {
	data, err := cluster.ConfigFile(enrollments)
	if err != nil {
		return nil, fmt.Errorf("%w: cluster switch: render the cluster config: %v", errUpgrade, err)
	}
	if c.CheckClusterConfig == nil {
		return nil, fmt.Errorf("%w: cluster switch: this release cannot check a cluster config", errUpgrade)
	}
	if err := c.CheckClusterConfig(data); err != nil {
		return nil, fmt.Errorf("%w: cluster switch: the runtime rejects the cluster config: %v", errUpgrade, err)
	}
	return data, nil
}

// checkCluster proves without writing that the declaration agrees with the
// running deployment: both roles run on the standalone member, the
// reconciler can switch and reads its config from the handoff directory, the
// management volumes sit in an approved pool, the standalone member passes
// the successor's startup check, every other member's pools exist there, no
// member carries a foreign enrollment, and the runtime accepts the rendered
// config.
// The runtime refuses to start in cluster mode otherwise, after both roles
// stopped.
//
// A plan that keeps the active cluster declaration (Cluster unset) stages
// nothing for the cluster: the reconciler already runs in cluster mode and
// reads the config staged by the switch, so only that is checked, and no
// other member is required.
func (c Coordinator) checkCluster(ctx context.Context, p Plan) error {
	cluster, err := desiredCluster(p)
	if err != nil || cluster == nil {
		return err
	}
	if !p.Cluster {
		return c.checkClusterKept(ctx, p, cluster)
	}
	original := cluster.Member(cluster.StandaloneMember)
	for _, r := range p.roles() {
		live, _, err := c.Writer.GetInstance(ctx, r.name)
		if err != nil {
			return err
		}
		if live == nil || live.Location != cluster.StandaloneMember {
			return fmt.Errorf("%w: cluster switch: role %s does not run on the standalone member %s", errUpgrade, r.name, cluster.StandaloneMember)
		}
		if pool := rolePool(live.Devices); !slices.Contains(original.Pools, pool) {
			return fmt.Errorf("%w: cluster switch: the management pool %s of role %s is not approved on member %s", errUpgrade, pool, r.name, original.Name)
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
		if file, _ := clusterConfigPath(argv); c.Dir != "" && file != path.Join(c.Dir, manifest.ClusterConfigName) {
			return fmt.Errorf("%w: cluster switch: the reconciler reads its cluster config outside the handoff directory", errUpgrade)
		}
	}
	// The successor refuses to start unless it reaches the standalone
	// member at its cluster address and that member's inventory passes, so
	// the same check runs here, before anything stops.
	if err := c.Writer.CheckMemberStartup(ctx, original.Name, original.Pools); err != nil {
		return fmt.Errorf("%w: cluster switch: the successor could not start on member %s: %v", errUpgrade, original.Name, err)
	}
	for _, member := range cluster.Members {
		if member.Name == original.Name {
			continue
		}
		for _, name := range member.Pools {
			pool, _, err := c.Writer.GetPool(ctx, name)
			if err != nil {
				return fmt.Errorf("%w: cluster switch: pool %s of member %s: %v", errUpgrade, name, member.Name, err)
			}
			if pool == nil || pool.Name != name || (len(pool.Locations) != 0 && !slices.Contains(pool.Locations, member.Name)) {
				return fmt.Errorf("%w: cluster switch: pool %s does not exist on member %s", errUpgrade, name, member.Name)
			}
		}
	}
	enrollments, err := c.memberEnrollments(ctx, cluster, false)
	if err != nil {
		return err
	}
	// An unmarked member is checked under the placeholder it compiles with.
	for _, member := range cluster.CompileEnrollments() {
		if enrollments[member.Name] == uuid.Nil {
			enrollments[member.Name] = member.ID
		}
	}
	_, err = c.clusterConfig(cluster, enrollments)
	return err
}

// checkClusterKept proves that the reconciler of a plan that keeps the
// cluster declaration already runs in cluster mode from the handoff
// directory.
func (c Coordinator) checkClusterKept(ctx context.Context, p Plan, cluster *manifest.ClusterSpec) error {
	live, _, err := c.Writer.GetInstance(ctx, p.Reconciler)
	if err != nil {
		return err
	}
	argv, err := roleArgs(live, "reconcile")
	if err != nil {
		return err
	}
	file, err := clusterConfigPath(argv)
	if err != nil {
		return err
	}
	if !clusterSwitched(live, cluster) {
		return fmt.Errorf("%w: the active revision declares a cluster, but the reconciler does not run in cluster mode", errUpgrade)
	}
	if c.Dir != "" && file != path.Join(c.Dir, manifest.ClusterConfigName) {
		return fmt.Errorf("%w: the reconciler reads its cluster config outside the handoff directory", errUpgrade)
	}
	return nil
}

// markMembers writes the enrollment marker of every unmarked member and
// proves that the runtime accepts the config under the resulting
// enrollments. The markers persist generated enrollments, so a resumed
// worker resolves the same ones. A plan that keeps the cluster declaration
// marks nothing.
func (c Coordinator) markMembers(ctx context.Context, p Plan) error {
	cluster, err := desiredCluster(p)
	if err != nil || cluster == nil || !p.Cluster {
		return err
	}
	enrollments, err := c.memberEnrollments(ctx, cluster, true)
	if err != nil {
		return err
	}
	_, err = c.clusterConfig(cluster, enrollments)
	return err
}

// stageClusterConfig writes the enrollment of the marked members where the
// switched reconciler reads it. The worker calls it only while the
// reconciler is stopped, so a running reconciler never sees a config other
// than the one it started with. It writes the same bytes on every attempt.
func (w upgradeWorker) stageClusterConfig(ctx context.Context, cluster *manifest.ClusterSpec) error {
	enrollments, err := w.memberEnrollments(ctx, cluster, false)
	if err != nil {
		return err
	}
	for name, id := range enrollments {
		if id == uuid.Nil {
			return fmt.Errorf("%w: cluster switch: member %s lost its enrollment marker", errUpgrade, name)
		}
	}
	data, err := w.clusterConfig(cluster, enrollments)
	if err != nil {
		return err
	}
	if current, err := policy.ReadFile(w.root, manifest.ClusterConfigName, int64(len(data)+1)); err == nil && bytes.Equal(current, data) {
		return nil
	}
	return policy.WriteFile(w.root, manifest.ClusterConfigName, data, 0600)
}

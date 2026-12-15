// Package managementplan holds the pure decisions about the management
// subset: the reconciler and broker roles, their identity and entrypoint, and
// the names they are declared under. Bootstrap planning, the runtime's role
// handler, the status diff, the management readback and the management
// handoff share these decisions. The package performs no I/O: callers observe
// native state read-only and pass it in, and only an explicitly authorized
// executor acts on a decision.
package managementplan

import (
	"errors"
	"fmt"
	"path"
	"slices"

	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// Role modes as the entrypoint names them.
const (
	Reconcile = "reconcile"
	Broker    = "broker"
)

// Entrypoint flags that identify a management role across a handoff.
const (
	// IdentityFlag carries the management identity of the reconciler. A
	// handoff replaces it.
	IdentityFlag = "-management-identity"
	// BrokerIdentityFlag carries the bootstrap identity of the broker. A
	// handoff keeps the broker's startup marker, so after a handoff it
	// names an earlier identity than the role's identity key.
	BrokerIdentityFlag = "-bootstrap-identity"
	// ClusterMemberFlag scopes a standalone reconciler to one member. The
	// handoff that switches a deployment into cluster mode replaces it, in
	// place, by ClusterConfigFlag.
	ClusterMemberFlag = "-cluster-member"
	// ClusterConfigFlag names the staged enrollment file of a reconciler in
	// cluster mode.
	ClusterConfigFlag = "-cluster-config"
	// StateDirFlag names the reconciler's handoff directory, which holds the
	// cluster config.
	StateDirFlag = "-bootstrap-state-dir"
	// CredentialsFlag names the reconciler's credential root. The credential
	// cutover and bootstrap put it last.
	CredentialsFlag = "-credentials-dir"
	// MetricsFlag makes the reconciler serve its metrics socket on the
	// metrics volume mount of the consumer. It is a switch.
	MetricsFlag = "-incus-metrics"
)

// ErrEntrypoint reports a role entrypoint that is not the expected
// management role.
var ErrEntrypoint = errors.New("the management role entrypoint is not recognized")

// Args splits a role's entrypoint and checks its binary and mode.
func Args(live *api.Instance, mode string) ([]string, error) {
	if live == nil {
		return nil, ErrEntrypoint
	}
	argv, err := shellquote.Split(live.Config["oci.entrypoint"])
	if err != nil || len(argv) < 3 || argv[1] != mode || argv[2] != "run" {
		return nil, ErrEntrypoint
	}
	// Homelab and newer images may launch via the runtime path; the
	// management image keeps /ko-app/incus-ops as a compatibility entry.
	if argv[0] != incusapi.BootstrapBinary && argv[0] != incusapi.RuntimeBinary {
		return nil, ErrEntrypoint
	}
	return argv, nil
}

// FlagValue reports whether argv carries flag exactly once, after the mode,
// with value, and returns its index.
func FlagValue(argv []string, flag, value string) (int, bool) {
	i := slices.Index(argv, flag)
	return i, i >= 3 && i+1 < len(argv) && argv[i+1] == value && !slices.Contains(argv[i+2:], flag)
}

// ReplaceFlag replaces the value of a flag that argv carries exactly once
// with from. It returns a copy.
func ReplaceFlag(argv []string, flag, from, to string) ([]string, bool) {
	i, ok := FlagValue(argv, flag, from)
	if !ok {
		return nil, false
	}
	argv = slices.Clone(argv)
	argv[i+1] = to
	return argv, true
}

// ClusterConfigPath is the staged enrollment file in the reconciler's
// handoff directory.
func ClusterConfigPath(argv []string) (string, error) {
	i := slices.Index(argv, StateDirFlag)
	if i < 3 || i+1 >= len(argv) || !path.IsAbs(argv[i+1]) || path.Clean(argv[i+1]) != argv[i+1] {
		return "", fmt.Errorf("the reconciler has no absolute %s for the cluster config", StateDirFlag)
	}
	return path.Join(argv[i+1], manifest.ClusterConfigName), nil
}

// ClusterSwitched reports whether a reconciler argv runs in cluster mode on
// the config in its handoff directory.
func ClusterSwitched(argv []string) bool {
	file, err := ClusterConfigPath(argv)
	if err != nil {
		return false
	}
	_, switched := FlagValue(argv, ClusterConfigFlag, file)
	return switched && !slices.Contains(argv, ClusterMemberFlag)
}

// SwitchToCluster returns the reconciler argv in cluster mode: the flag
// ClusterMemberFlag with the standalone member is replaced, in place, by
// ClusterConfigFlag with the staged file. It is idempotent.
func SwitchToCluster(argv []string, standaloneMember string) ([]string, error) {
	file, err := ClusterConfigPath(argv)
	if err != nil {
		return nil, err
	}
	if ClusterSwitched(argv) {
		return argv, nil
	}
	i, scoped := FlagValue(argv, ClusterMemberFlag, standaloneMember)
	if !scoped || slices.Contains(argv, ClusterConfigFlag) {
		return nil, fmt.Errorf("the reconciler does not run as %s %s, so it cannot switch to cluster mode",
			ClusterMemberFlag, standaloneMember)
	}
	argv = slices.Clone(argv)
	argv[i], argv[i+1] = ClusterConfigFlag, file
	return argv, nil
}

// BeforeClusterSwitch is the inverse of SwitchToCluster. It leaves an
// unswitched reconciler unchanged.
func BeforeClusterSwitch(argv []string, standaloneMember string) []string {
	if !ClusterSwitched(argv) {
		return argv
	}
	file, _ := ClusterConfigPath(argv)
	i, _ := FlagValue(argv, ClusterConfigFlag, file)
	argv = slices.Clone(argv)
	argv[i], argv[i+1] = ClusterMemberFlag, standaloneMember
	return argv
}

// SetMetricsFlag returns the reconciler argv with MetricsFlag set to enabled.
// The switch goes before the credential root, which stays last, so that a
// credential cutover still recognizes its position. It is idempotent.
func SetMetricsFlag(argv []string, enabled bool) []string {
	out := make([]string, 0, len(argv)+1)
	for _, arg := range argv {
		if arg != MetricsFlag {
			out = append(out, arg)
		}
	}
	if !enabled {
		return out
	}
	i := slices.Index(out, CredentialsFlag)
	if i < 0 {
		return append(out, MetricsFlag)
	}
	return slices.Insert(out, i, MetricsFlag)
}

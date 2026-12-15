// Package management coordinates the GitOps handoff between management releases.
package management

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	workerName = "ops-management-upgrade"
	workerKey  = "user.incus-ops.upgrade-revision"
	planFile   = "management-upgrade.json"
	// transitionLock serializes fencing by the helper with superseding by
	// the old reconciler. Both mount the handoff volume.
	transitionLock = "management-upgrade.lock"
	onlineFile     = "management-online"
	maxPlanBytes   = 10 * manifest.MaxInputBytes
	// maxReason bounds the recorded cause of an aborted plan.
	maxReason = 512
)

var (
	commitID   = regexp.MustCompile(`^[a-f0-9]{40}$`)
	errUpgrade = errors.New("management upgrade state is unavailable or incompatible")
)

type phase string

const (
	staged phase = "staged"
	// aborted ends a plan that the target release could not reproduce
	// before fencing. The old roles kept running; a new candidate replaces it.
	aborted  phase = "aborted"
	fenced   phase = "fenced"
	broker   phase = "broker"
	released phase = "released"
	complete phase = "complete"
)

type Plan struct {
	Owner           uuid.UUID
	Bootstrap       string
	PreviousCommit  string
	Commit          string
	From            string
	To              string
	FromImage       string
	ToImage         string
	Architecture    string
	Reconciler      string
	Broker          string
	ReconcilerSpec  string
	BrokerSpec      string
	Snapshot        json.RawMessage
	Phase           phase
	BrokerStopped   time.Time
	ControlRevision *policy.Revision `json:",omitempty"`
	ControlSession  *uuid.UUID       `json:",omitempty"`
	// Settings holds the network and handoff configuration changes per role.
	// Plans written by releases without settings support omit the field.
	Settings map[string]SettingsChange `json:",omitempty"`
	// IdentityScheme is the management identity scheme of To. Plans written
	// by releases before scheme 2 omit it and use scheme 1.
	IdentityScheme int `json:",omitempty"`
	// Reason records why an aborted plan could not be executed.
	Reason string `json:",omitempty"`
	// Cluster marks a handoff that stages the cluster declaration of the
	// desired snapshot, such as the switch of a standalone reconciler to
	// cluster mode. Plans without it omit the field.
	Cluster bool `json:",omitempty"`
	// ControlCutover is recorded only when the legacy writer is fenced.
	ControlCutover *ControlCutover `json:",omitempty"`
}

// scheme returns the identity scheme of To.
func (p Plan) scheme() int {
	if p.IdentityScheme == 0 {
		return manifest.PreviousManagementIdentityScheme
	}
	return p.IdentityScheme
}

// SettingsChange records the reviewed role settings before and after the
// handoff. The worker applies them while the role is stopped.
type SettingsChange struct {
	From manifest.RoleSettings
	To   manifest.RoleSettings
}

func (p Plan) valid() bool {
	if p.Owner == uuid.Nil || !commitID.MatchString(p.Bootstrap) || !commitID.MatchString(p.PreviousCommit) ||
		!commitID.MatchString(p.Commit) || p.Commit == p.PreviousCommit || !policy.ValidDigest(p.From) ||
		!policy.ValidDigest(p.To) || p.From == p.To || !policy.ValidDigest(p.FromImage) ||
		!policy.ValidDigest(p.ToImage) || !policy.ValidDigest(p.ReconcilerSpec) || !policy.ValidDigest(p.BrokerSpec) ||
		p.Architecture == "" || p.Reconciler == "" || p.Broker == "" || p.Reconciler == p.Broker ||
		p.Reconciler == workerName || p.Broker == workerName || len(p.Snapshot) == 0 {
		return false
	}
	if c := p.ControlCutover; c != nil && (c.Member == uuid.Nil || c.Member == c.Previous || c.Pool == "" || p.Phase == staged || p.Phase == aborted) {
		return false
	}
	for name, change := range p.Settings {
		if (name != p.Reconciler && name != p.Broker) || change.From.Equal(change.To) ||
			(name != p.Reconciler && (change.From.MetricsConsumer != "" || change.To.MetricsConsumer != "")) ||
			(change.From.Network == "") != (change.To.Network == "") || !handoffKeys(change.From) || !handoffKeys(change.To) {
			return false
		}
	}
	if p.FromImage == p.ToImage && len(p.Settings) == 0 && !p.Cluster {
		return false
	}
	if (p.ControlRevision == nil) != (p.ControlSession == nil) || (p.ControlRevision != nil && (!p.ControlRevision.Valid() || *p.ControlSession == uuid.Nil || p.Phase == staged || p.Phase == aborted)) {
		return false
	}
	switch p.IdentityScheme {
	case 0, manifest.PreviousManagementIdentityScheme, manifest.ManagementIdentityScheme:
	default:
		return false
	}
	if (p.Phase == aborted) != (p.Reason != "") || len(p.Reason) > maxReason || !utf8.ValidString(p.Reason) {
		return false
	}
	switch p.Phase {
	case staged, aborted, fenced:
		return p.BrokerStopped.IsZero()
	case broker, released, complete:
		return !p.BrokerStopped.IsZero()
	default:
		return false
	}
}

func handoffKeys(settings manifest.RoleSettings) bool {
	for key := range settings.Config {
		if !manifest.HandoffConfigKey(key) {
			return false
		}
	}
	return true
}

func ReadPlan(root *os.Root) (Plan, error) {
	raw, err := policy.ReadFile(root, planFile, maxPlanBytes)
	if err != nil {
		return Plan{}, err
	}
	var plan Plan
	if err := policy.DecodeStrict(raw, &plan); err != nil || !plan.valid() {
		return Plan{}, errUpgrade
	}
	return plan, nil
}

func writePlan(root *os.Root, plan Plan) error {
	if !plan.valid() {
		return errUpgrade
	}
	raw, err := json.Marshal(plan)
	if err != nil || len(raw) > maxPlanBytes {
		return errUpgrade
	}
	return policy.WriteFile(root, planFile, raw, 0600)
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Desired decodes the staged snapshot and proves that this release reproduces
// the plan's target identity under the plan's identity scheme.
func (p Plan) Desired() (manifest.Set, error) {
	set, err := manifest.DecodeSnapshot(p.Snapshot)
	if err != nil {
		return manifest.Set{}, fmt.Errorf("%w: this release cannot decode the staged snapshot", errUpgrade)
	}
	id, err := set.ManagementIdentityOf(p.scheme())
	if err != nil {
		return manifest.Set{}, fmt.Errorf("%w: management identity scheme %d: %v", errUpgrade, p.scheme(), err)
	}
	if id != p.To {
		return manifest.Set{}, fmt.Errorf("%w: this release computes management identity %s for the staged snapshot, the plan expects %s (scheme %d)",
			errUpgrade, id, p.To, p.scheme())
	}
	return set, nil
}

// abortReason bounds an error for the plan checkpoint.
func abortReason(err error) string {
	reason := err.Error()
	for len(reason) > maxReason {
		_, size := utf8.DecodeLastRuneInString(reason)
		reason = reason[:len(reason)-size]
	}
	if reason == "" {
		reason = errUpgrade.Error()
	}
	return reason
}

// MayOpenJournal excludes the retiring process even if the host restarts it
// after the worker has fenced it and before it has replaced its root.
func MayOpenJournal(dir string, owner uuid.UUID, identity string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return errUpgrade
	}
	defer func() { _ = root.Close() }()
	p, err := ReadPlan(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || p.Owner != owner {
		return errUpgrade
	}
	switch {
	case p.From == identity && (p.Phase == staged || p.Phase == aborted):
		return nil
	case p.To == identity && (p.Phase == released || p.Phase == complete):
		return nil
	default:
		return errUpgrade
	}
}

func MarkOnline(root *os.Root, p Plan) error {
	return policy.WriteFile(root, onlineFile, []byte(p.Commit+"\n"), 0600)
}

func online(root *os.Root, p Plan) bool {
	raw, err := policy.ReadFile(root, onlineFile, 64)
	return err == nil && bytes.Equal(raw, []byte(p.Commit+"\n"))
}

// AwaitingSuccessor reports that the exact new release has permission to
// reopen this journal and acknowledge the handoff.
func (p Plan) AwaitingSuccessor(identity string) bool {
	return p.Phase == released && p.To == identity
}

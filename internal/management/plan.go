// Package management coordinates the GitOps handoff between management releases.
package management

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	workerName   = "ops-management-upgrade"
	workerKey    = "user.incus-ops.upgrade-revision"
	planFile     = "management-upgrade.json"
	onlineFile   = "management-online"
	maxPlanBytes = 10 * manifest.MaxInputBytes
)

var (
	commitID   = regexp.MustCompile(`^[a-f0-9]{40}$`)
	errUpgrade = errors.New("management upgrade state is unavailable or incompatible")
)

type phase string

const (
	staged   phase = "staged"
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
	if (p.ControlRevision == nil) != (p.ControlSession == nil) || (p.ControlRevision != nil && (!p.ControlRevision.Valid() || *p.ControlSession == uuid.Nil || p.Phase == staged)) {
		return false
	}
	switch p.Phase {
	case staged, fenced:
		return p.BrokerStopped.IsZero()
	case broker, released, complete:
		return !p.BrokerStopped.IsZero()
	default:
		return false
	}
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

func (p Plan) Desired() (manifest.Set, error) {
	set, err := manifest.DecodeSnapshot(p.Snapshot)
	if err != nil {
		return manifest.Set{}, errUpgrade
	}
	id, err := set.ManagementIdentity()
	if err != nil || id != p.To {
		return manifest.Set{}, errUpgrade
	}
	return set, nil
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
	case p.From == identity && p.Phase == staged:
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

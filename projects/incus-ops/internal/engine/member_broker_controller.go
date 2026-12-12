package engine

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// memberBrokerType is the sanitized status of one member broker, keyed by the
// member's enrollment ID. It carries no credential or material.
const (
	memberBrokerType  = "MemberBrokerStatuses.incus-ops.io"
	memberBrokerRound = 6 * time.Minute
)

// Member broker reasons. Policy and material reasons are shared with the
// original broker's status.
const (
	memberBrokerReady       = "member_broker_ready"
	memberBrokerUnavailable = "member_broker_unavailable"
	// memberBrokerPinPending: the broker of this incarnation has not
	// published its self-signed certificate yet, so none is accepted.
	memberBrokerPinPending = "member_broker_pin_pending"
	// memberBrokerReleaseHeld: the broker keeps running an earlier release.
	// Rolling member brokers with the management upgrade is not built yet.
	memberBrokerReleaseHeld = "member_broker_release_held"
)

type memberBrokerStatus struct {
	Member       string
	Instance     string
	Release      string
	Architecture string
	Init         journal.Digest
	// Launched is set while the broker runs and its member's launch
	// volumes are prepared.
	Launched bool
	Session  string
	Revision policy.Revision
	// Ready is set when the broker acknowledged the member's current
	// policy and holds every binding's material.
	Ready          bool
	Reason         string
	Material       journal.Digest
	MaterialReason string
	ReleaseHeld    bool
	// ObservedAt is when the round that produced this status ended.
	ObservedAt time.Time
}

func (s memberBrokerStatus) DeepCopy() memberBrokerStatus { return s }

type memberBrokerExtension struct{}

func (memberBrokerExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: memberBrokerType, DefaultNamespace: observer.Namespace}
}

type memberBrokerResource = typed.Resource[memberBrokerStatus, memberBrokerExtension]

// memberBrokerController keeps each member broker created and running,
// prepares and publishes that member's complete policy through its own
// enrollment's client, and delivers its bindings' material after that
// member's acknowledgment. Members progress independently: one member being
// offline or unacknowledged holds only its own workloads.
type memberBrokerController struct {
	brokers *memberBrokers
	st      state.State
	// causes holds the last logged failure per member, so a retried round
	// logs its cause once and again only when it changes.
	causes map[string]string
}

func (c *memberBrokerController) Name() string { return "MemberBrokerController" }
func (c *memberBrokerController) Inputs() []controller.Input {
	return []controller.Input{{Namespace: observer.Namespace, Type: sourceType, Kind: controller.InputWeak}}
}
func (c *memberBrokerController) Outputs() []controller.Output {
	return []controller.Output{{Type: memberBrokerType, Kind: controller.OutputExclusive}}
}

func (c *memberBrokerController) Run(ctx context.Context, r controller.Runtime, logger *zap.Logger) error {
	ticker := time.NewTicker(policyInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		for _, id := range c.brokers.ids() {
			status, cause := c.sync(ctx, c.brokers.byID[id])
			status.ObservedAt = time.Now().UTC()
			c.logCause(logger, id, status, cause)
			empty := typed.NewResource[memberBrokerStatus, memberBrokerExtension](metadata(memberBrokerType, id), memberBrokerStatus{})
			if err := r.Modify(ctx, empty, func(value resource.Resource) error {
				*value.(*memberBrokerResource).TypedSpec() = status
				return nil
			}); err != nil {
				return err
			}
		}
		r.ResetRestartBackoff()
		select {
		case <-ctx.Done():
			return nil
		case <-r.EventCh():
		case <-ticker.C:
		}
	}
	return nil
}

func (s *memberBrokers) ids() []string {
	ids := make([]string, 0, len(s.byID))
	for id := range s.byID {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// sync runs one round for one member broker.
// logCause names why a member broker is not ready. The status carries only a
// reason code; the error holds member, volume and native operation details,
// never key material.
func (c *memberBrokerController) logCause(logger *zap.Logger, id string, status memberBrokerStatus, cause error) {
	if logger == nil {
		return
	}
	text := ""
	if cause != nil {
		text = status.Reason + ": " + cause.Error()
	}
	if c.causes == nil {
		c.causes = make(map[string]string)
	}
	if c.causes[id] == text {
		return
	}
	c.causes[id] = text
	if cause == nil {
		logger.Info("member broker recovered", zap.String("member", status.Member), zap.String("reason", status.Reason))
		return
	}
	logger.Warn("member broker not ready", zap.String("member", status.Member), zap.String("reason", status.Reason), zap.Error(cause))
}

func (c *memberBrokerController) sync(ctx context.Context, b *memberBroker) (status memberBrokerStatus, cause error) {
	// A member that stops answering must not hold the other members'
	// rounds forever; an image import over a WAN link needs minutes.
	ctx, cancel := context.WithTimeout(ctx, memberBrokerRound)
	defer cancel()
	s := c.brokers
	status = memberBrokerStatus{Member: b.member.Name, Instance: b.instanceName(), Reason: "policy_waiting_for_source"}
	// Whatever holds the next policy back, material already delivered to
	// this broker is kept fresh.
	delivered := false
	defer func() {
		if b.material != nil && !delivered && status.Launched {
			status.Material, status.MaterialReason = b.material.renew(ctx, b.rpc)
		}
	}()
	active, err := readSource(ctx, c.st)
	if err != nil || active.graph == nil {
		return status, err
	}
	if active.graph.managementPending() {
		status.Reason = statusReason(errManagementUnavailable)
		return status, err
	}
	w, _, err := s.members.writer(ctx, b.member.ID.String())
	if err != nil {
		// The last launcher stays: its fences read live broker state.
		status.Reason = statusReason(err)
		return status, err
	}
	release, err := releaseOf(active.graph)
	if err != nil {
		status.Reason = memberBrokerUnavailable
		return status, err
	}
	launch, observed, err := s.provision(ctx, b, w, release)
	status.Release, status.Architecture, status.Init, status.ReleaseHeld = observed.release, observed.architecture, observed.init, observed.held
	if err != nil {
		status.Reason = memberBrokerUnavailable
		if errors.Is(err, errMemberBrokerPin) {
			status.Reason = memberBrokerPinPending
		}
		return status, err
	}
	b.setLauncher(w, launch)
	status.Launched = true

	prepared, err := s.store.MemberPolicy(ctx, b.member.ID)
	if err != nil || (prepared.Revision.Valid() && prepared.Revision.Epoch != b.epoch) {
		status.Reason = "policy_journal_unavailable"
		return status, err
	}
	var blockedReason string
	if active.Fresh {
		var before policy.Snapshot
		if prepared.Revision.Valid() {
			if before, err = policy.DecodeBundle(prepared.Data); err != nil {
				status.Reason = "policy_journal_unavailable"
				return status, err
			}
		}
		served := func(n node) bool { return n.memberID() == b.member.ID.String() }
		grants, pending, err := bindingGrants(ctx, s.store, w, active.graph, before.Bundle.Bindings, served)
		if err != nil {
			status.Reason = "policy_ownership_unavailable"
			return status, err
		}
		blockedReason = pending
		if prepared, err = s.store.PrepareMemberPolicy(ctx, active.Revision, b.member.ID, b.epoch, grants); err != nil {
			status.Reason = "policy_prepare_blocked"
			return status, err
		}
	}
	if !prepared.Revision.Valid() {
		return status, err
	}
	status.Revision = prepared.Revision
	ack, err := publishMemberPolicy(ctx, s.store, s.clients, b.member.ID, prepared)
	if errors.Is(err, journal.ErrStale) {
		status.Reason = "policy_publish_blocked"
		return status, err
	}
	snapshot, decodeErr := policy.DecodeBundle(prepared.Data)
	if err != nil || decodeErr != nil || !ack.Current(prepared.Revision, time.Now(), brokerAckMaxAge) ||
		len(ack.Ready) != len(snapshot.Bundle.Bindings) {
		status.Reason = "policy_waiting_for_ack"
		return status, err
	}
	for _, binding := range snapshot.Bundle.Bindings {
		if !slices.Contains(ack.Ready, binding.ID) {
			status.Reason = "policy_waiting_for_ack"
			return status, err
		}
	}
	if live, err := b.rpc.GetStatus(ctx); err == nil {
		if session, err := uuid.Parse(live.GetSession()); err == nil {
			status.Session = session.String()
		}
	}
	status.Reason = "policy_acknowledged"
	if b.material != nil && prepared.Source == active.Revision {
		status.Material, status.MaterialReason = b.material.deliver(ctx, b.rpc, active.graph.protected, prepared.Revision, snapshot.Bundle.Bindings)
		delivered = true
		if status.MaterialReason != materialDelivered {
			return status, err
		}
	}
	status.Ready = true
	status.Reason = memberBrokerReady
	switch {
	case blockedReason != "":
		status.Reason = blockedReason
	case observed.held:
		status.Reason = memberBrokerReleaseHeld
	}
	return status, nil
}

package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// memberBrokerType is the sanitized status of one member broker, keyed by the
// member's enrollment ID. It carries no credential or material.
const (
	memberBrokerType  = "MemberBrokerStatuses.incus-ops.io"
	memberBrokerRound = 6 * time.Minute
	// slowRound is how long a round runs before its steps are logged.
	slowRound = 5 * time.Second
	// memberBrokerVerify is how long a verified member broker is reused.
	// A round then only exchanges policy and material, which keeps the
	// acknowledgment fresh when each member read takes seconds.
	memberBrokerVerify = time.Minute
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
	AckFailure     string
	ClockAheadMS   int64
	// ObservedAt is when the round that produced this status ended.
	ObservedAt time.Time
}

func (s memberBrokerStatus) DeepCopy() memberBrokerStatus { return s }

type memberBrokerExtension struct{}

func (memberBrokerExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: memberBrokerType, DefaultNamespace: observer.Namespace}
}

type memberBrokerResource = typed.Resource[memberBrokerStatus, memberBrokerExtension]

// Each member broker has its own controller, so a slow native operation or
// policy ACK cannot delay another member's material renewal.
type memberBrokerController struct {
	brokers *memberBrokers
	broker  *memberBroker
	st      state.State
	// lastCause suppresses duplicate logs for a retried round.
	lastCause string
	// timings of the current round's steps, for the slow-round log.
	timings string
	last    time.Time
	// verifyEvery bounds how long a verified broker instance, its volumes
	// and its launcher are reused without reading the member again. Zero
	// verifies every round. A failed policy exchange drops the reuse.
	verifyEvery time.Duration
	verified    time.Time
	cache       verifiedBroker
}

// verifiedBroker is what the last full verification of a member broker
// established, for the writer and release it was made with.
type verifiedBroker struct {
	writer   *incusapi.Writer
	release  memberRelease
	observed memberBrokerState
	launch   *boundLauncher
}

// mark records how long the step that just ended took.
func (c *memberBrokerController) mark(step string) {
	now := time.Now()
	c.timings += fmt.Sprintf(" %s=%s", step, now.Sub(c.last).Round(100*time.Millisecond))
	c.last = now
}

func (c *memberBrokerController) Name() string {
	return "MemberBrokerController-" + c.broker.member.ID.String()
}

func (c *memberBrokerController) Inputs() []controller.Input {
	return []controller.Input{{Namespace: observer.Namespace, Type: sourceType, Kind: controller.InputWeak}}
}
func (c *memberBrokerController) Outputs() []controller.Output {
	return []controller.Output{{Type: memberBrokerType, Kind: controller.OutputShared}}
}

func (c *memberBrokerController) Run(ctx context.Context, r controller.Runtime, logger *zap.Logger) error {
	ticker := time.NewTicker(policyInterval)
	defer ticker.Stop()
	id := c.broker.member.ID.String()
	for ctx.Err() == nil {
		round := time.Now()
		c.timings, c.last = "", round
		status, cause := c.sync(ctx, c.broker)
		status.ObservedAt = time.Now().UTC()
		if spent := time.Since(round); spent > slowRound && logger != nil {
			logger.Info("slow member broker round", zap.String("member", status.Member), zap.String("reason", status.Reason),
				zap.Duration("round", spent), zap.String("steps", strings.TrimSpace(c.timings)))
		}
		c.logCause(logger, status, cause)
		empty := typed.NewResource[memberBrokerStatus, memberBrokerExtension](metadata(memberBrokerType, id), memberBrokerStatus{})
		if err := r.Modify(ctx, empty, func(value resource.Resource) error {
			*value.(*memberBrokerResource).TypedSpec() = status
			return nil
		}); err != nil {
			return err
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

// logCause names why a member broker is not ready. The status carries only a
// reason code; the error holds member, volume and native operation details,
// never key material.
func (c *memberBrokerController) logCause(logger *zap.Logger, status memberBrokerStatus, cause error) {
	if logger == nil {
		return
	}
	text := ""
	if cause != nil {
		text = status.Reason + ": " + cause.Error()
	}
	if c.lastCause == text {
		return
	}
	c.lastCause = text
	if cause == nil {
		logger.Info("member broker recovered", zap.String("member", status.Member), zap.String("reason", status.Reason))
		return
	}
	logger.Warn("member broker not ready", zap.String("member", status.Member), zap.String("reason", status.Reason), zap.Error(cause))
}

// sync runs one round for one member broker.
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
	c.mark("source")
	w, _, err := s.members.writer(ctx, b.member.ID.String())
	c.mark("writer")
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
	var launch *boundLauncher
	var observed memberBrokerState
	if cached := c.cache; c.verifyEvery > 0 && !c.verified.IsZero() && time.Since(c.verified) < c.verifyEvery &&
		cached.launch != nil && cached.writer == w && reflect.DeepEqual(cached.release, release) && b.launcher() == cached.launch {
		launch, observed = cached.launch, cached.observed
	} else {
		c.verified = time.Time{}
		launch, observed, err = s.provision(ctx, b, w, release, c.mark)
		if err == nil {
			c.cache, c.verified = verifiedBroker{writer: w, release: release, observed: observed, launch: launch}, time.Now()
		}
	}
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
	c.mark("provision")

	prepared, err := s.store.MemberPolicy(ctx, b.member.ID)
	if err != nil || (prepared.Revision.Valid() && prepared.Revision.Epoch != b.epoch) {
		status.Reason = "policy_journal_unavailable"
		return status, err
	}
	var blockedReason string
	if active.usable() && !active.graph.inclusion.Partial() {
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
		c.mark("grants")
		if prepared, err = s.store.PrepareMemberPolicy(ctx, active.Revision, b.member.ID, b.epoch, grants); err != nil {
			status.Reason = "policy_prepare_blocked"
			return status, err
		}
	}
	if !prepared.Revision.Valid() {
		return status, err
	}
	status.Revision = prepared.Revision
	c.mark("prepare")
	ack, err := publishMemberPolicy(ctx, s.store, s.clients, b.member.ID, prepared)
	c.mark("publish")
	if errors.Is(err, journal.ErrStale) {
		status.Reason = "policy_publish_blocked"
		return status, err
	}
	snapshot, decodeErr := policy.DecodeBundle(prepared.Data)
	if err != nil {
		// The broker may be gone: verify it again next round.
		c.verified = time.Time{}
		status.Reason = "policy_waiting_for_ack"
		status.AckFailure = "policy_exchange_failed"
		var rejection brokercontrol.AckRejection
		if errors.As(err, &rejection) {
			status.AckFailure = rejection.Reason
			status.ClockAheadMS = rejection.ClockAhead.Milliseconds()
		}
		return status, err
	}
	if decodeErr != nil || !ack.Current(prepared.Revision, time.Now(), brokerAckMaxAge) ||
		len(ack.Ready) != len(snapshot.Bundle.Bindings) {
		status.Reason = "policy_waiting_for_ack"
		status.AckFailure = "broker_ack_incomplete"
		return status, nil
	}
	for _, binding := range snapshot.Bundle.Bindings {
		if !slices.Contains(ack.Ready, binding.ID) {
			status.Reason = "policy_waiting_for_ack"
			status.AckFailure = "binding_inventory_incomplete"
			return status, nil
		}
	}
	if live, err := b.rpc.GetStatus(ctx); err == nil {
		if session, err := uuid.Parse(live.GetSession()); err == nil {
			status.Session = session.String()
		}
	}
	c.mark("status")
	status.Reason = "policy_acknowledged"
	if b.material != nil && prepared.Source == active.Revision {
		status.Material, status.MaterialReason = b.material.deliver(ctx, b.rpc, active.graph.protected, prepared.Revision, snapshot.Bundle.Bindings)
		delivered = true
		c.mark("deliver")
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

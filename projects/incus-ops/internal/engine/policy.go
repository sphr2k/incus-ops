package engine

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

const (
	brokerPolicyType = "BrokerPolicyStatuses.incus-ops.io"
	brokerPolicyID   = "active"
	policyInterval   = 2 * time.Second
	brokerAckMaxAge  = 20 * time.Second
)

type BrokerPolicyConfig struct {
	TCPClient  *brokercontrol.Client
	ControlDir string
	Epoch      uuid.UUID
}

func (cfg BrokerPolicyConfig) enabled() bool {
	return cfg != (BrokerPolicyConfig{})
}

// OpenClient selects the broker transport for both the reconciler and the
// management handoff worker. The caller closes the returned client.
func (cfg BrokerPolicyConfig) OpenClient() (*brokercontrol.Client, error) {
	if !cfg.valid() {
		return nil, errors.New("invalid broker policy configuration")
	}
	if cfg.TCPClient != nil {
		return cfg.TCPClient, nil
	}
	return brokercontrol.NewClient(filepath.Join(cfg.ControlDir, brokercontrol.SocketName))
}

type policyStatus struct {
	Source   journal.Revision
	Revision policy.Revision
	Reason   string
	Refresh  journal.Digest
	// Material is a digest of the delivered material generations, and
	// MaterialReason the worst outstanding delivery reason. Both are empty
	// while the reconciler does not act as the material authority.
	Material       journal.Digest
	MaterialReason string
}

func (s policyStatus) DeepCopy() policyStatus { return s }

type policyExtension struct{}

func (policyExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: brokerPolicyType, DefaultNamespace: observer.Namespace}
}

type policyResource = typed.Resource[policyStatus, policyExtension]

type policyController struct {
	store  *journal.Journal
	native policyInstanceReader
	rpc    *brokercontrol.Client
	st     state.State
	epoch  uuid.UUID
	// material is set when the reconciler holds the provider credentials and
	// delivers workload material itself.
	material *materialDelivery
	// members is set in cluster mode. The one broker client reaches the
	// original member's broker, so only its workloads receive grants.
	members *memberDispatch
}

type policyInstanceReader interface {
	GetInstance(context.Context, string) (*api.Instance, string, error)
	OCIArgv(context.Context, *api.Instance) ([]string, error)
}

func (c *policyController) Name() string { return "BrokerPolicyController" }
func (c *policyController) Inputs() []controller.Input {
	return []controller.Input{{Namespace: observer.Namespace, Type: sourceType, Kind: controller.InputWeak}}
}
func (c *policyController) Outputs() []controller.Output {
	return []controller.Output{{Type: brokerPolicyType, Kind: controller.OutputExclusive}}
}

func (c *policyController) Run(ctx context.Context, r controller.Runtime, _ *zap.Logger) error {
	ticker := time.NewTicker(policyInterval)
	defer ticker.Stop()
	updates := make(chan struct{}, 1)
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go watchBroker(watchCtx, c.rpc, updates)
	for ctx.Err() == nil {
		status := c.sync(ctx)
		empty := typed.NewResource[policyStatus, policyExtension](metadata(brokerPolicyType, brokerPolicyID), policyStatus{})
		if err := r.Modify(ctx, empty, func(value resource.Resource) error {
			*value.(*policyResource).TypedSpec() = status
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
		case <-updates:
		}
	}
	return nil
}

func (c *policyController) sync(ctx context.Context) (status policyStatus) {
	// Whatever holds the next policy back, the material already delivered
	// for the previous one is kept fresh.
	delivered := false
	defer func() {
		if c.material != nil && !delivered {
			status.Material, status.MaterialReason = c.material.renew(ctx, c.rpc)
		}
	}()
	active, sourceErr := readSource(ctx, c.st)
	status = policyStatus{Source: active.Revision, Reason: "policy_waiting_for_source"}
	if sourceErr == nil && active.graph != nil && active.graph.managementPending() {
		status.Reason = statusReason(errManagementUnavailable)
		return status
	}
	prepared, err := c.store.PreparedPolicy(ctx, c.epoch)
	if err != nil {
		status.Reason = "policy_journal_unavailable"
		return status
	}
	var blockedReason string
	if sourceErr == nil && active.Fresh && active.graph != nil {
		var before policy.Snapshot
		if prepared.Revision.Valid() {
			before, err = policy.DecodeBundle(prepared.Data)
			if err != nil {
				status.Reason = "policy_journal_unavailable"
				return status
			}
		}
		grants, pending, err := c.grants(ctx, active.graph, before.Bundle.Bindings)
		if err != nil {
			status.Reason = "policy_ownership_unavailable"
			return status
		}
		blockedReason = pending
		prepared, err = c.store.PreparePolicyWithCredentials(ctx, active.Revision, c.epoch, grants, active.graph.registries, active.graph.dns)
		if err != nil {
			status.Reason = "policy_prepare_blocked"
			return status
		}
	}
	if !prepared.Revision.Valid() {
		return status
	}
	status.Revision = prepared.Revision
	err = c.store.PublishPreparedPolicy(ctx, prepared, func(p journal.PolicyPublication) error {
		return c.rpc.ApplyPolicy(ctx, p.Data, p.Revision)
	})
	if err != nil {
		status.Reason = "policy_publish_blocked"
		return status
	}
	status.Source = prepared.Source
	ack, err := readBrokerAck(ctx, c.rpc, prepared.Revision)
	snapshot, decodeErr := policy.DecodeBundle(prepared.Data)
	if err != nil || decodeErr != nil || !ack.Current(prepared.Revision, time.Now(), brokerAckMaxAge) ||
		len(ack.Ready) != len(snapshot.Bundle.Bindings) {
		status.Reason = "policy_waiting_for_ack"
		return status
	}
	for _, binding := range snapshot.Bundle.Bindings {
		if !slices.Contains(ack.Ready, binding.ID) {
			status.Reason = "policy_waiting_for_ack"
			return status
		}
	}
	if report, err := readBrokerRefresh(ctx, c.rpc, prepared.Revision); err == nil &&
		report.Current(prepared.Revision, time.Now(), brokerAckMaxAge) {
		data, _ := json.Marshal(report.Results)
		status.Refresh = journal.Hash(data)
	}
	// Material is resolved against the protected sources of the same accepted
	// snapshot the acknowledged policy was prepared from.
	if c.material != nil && sourceErr == nil && active.graph != nil && prepared.Source == active.Revision {
		status.Material, status.MaterialReason = c.material.deliver(ctx, c.rpc, active.graph.protected, prepared.Revision, snapshot.Bundle.Bindings)
		delivered = true
	}
	status.Reason = "policy_acknowledged"
	if blockedReason != "" {
		status.Reason = blockedReason
	}
	return status
}

func (c *policyController) grants(ctx context.Context, desired *graph, previous []policy.Binding) ([]policy.Binding, string, error) {
	// In cluster mode the one broker client reaches the original member's
	// broker, so only its workloads receive grants here.
	served := func(n node) bool {
		member, placed := n.Member()
		return c.members == nil || (placed && c.members.isOriginal(member))
	}
	return bindingGrants(ctx, c.store, c.native, desired, previous, served)
}

// bindingGrants builds the Doppler grants of one broker: those of the desired
// bound workloads served selects, verified against the journal and the live
// instance that native reads.
func bindingGrants(ctx context.Context, store *journal.Journal, native policyInstanceReader, desired *graph, previous []policy.Binding,
	served func(node) bool,
) ([]policy.Binding, string, error) {
	prior := make(map[manifest.Identity]policy.Binding, len(previous))
	for _, binding := range previous {
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: binding.Project, Name: binding.Instance}
		prior[key] = binding
	}
	var grants []policy.Binding
	var blockedReason string
	for _, n := range desired.nodes {
		if n.binding == nil || n.binding.Provider != policy.Doppler {
			continue
		}
		if !served(n) {
			continue
		}
		entry, err := store.Get(ctx, n.key)
		if err != nil {
			return nil, "", err
		}
		if entry.Applied == nil || entry.Applied.Retained {
			continue
		}
		grant := policy.Binding{
			ResourceID:      entry.Applied.Marker.Resource,
			Project:         n.key.Project,
			Instance:        n.key.Name,
			Provider:        policy.Doppler,
			Env:             maps.Clone(n.binding.Env),
			Files:           maps.Clone(n.binding.Files),
			FileActivations: maps.Clone(n.binding.FileActivations),
			MountRoots:      slices.Clone(n.binding.MountRoots),
			Outputs:         maps.Clone(n.binding.Outputs),
		}
		if n.instance != nil && n.instance.Spec.PowerState == "Running" && n.binding.RefreshInterval > 0 {
			grant.RefreshInterval = n.binding.RefreshInterval
		}
		old := prior[n.key]
		unchanged := old.ResourceID == grant.ResourceID && old.Provider == grant.Provider &&
			maps.Equal(old.Env, grant.Env) && maps.Equal(old.Files, grant.Files) && sameOutputSelectors(old.Outputs, grant.Outputs)
		pending := entry.Pending
		inPlace := pending != nil && pending.RetainsResource(grant.ResourceID)
		if pending != nil && (!inPlace || !unchanged ||
			pending.Action == journal.Rebuild && !old.SameGrant(grant)) {
			continue
		}
		live, etag, err := native.GetInstance(ctx, n.key.Name)
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			continue
		}
		if err != nil || live == nil || !incusapi.ExactETag(etag) {
			// A failed read can retain an exact prior grant for this
			// incarnation. It cannot grant a new mapping, or keep a
			// different binding that Git removed from the bundle.
			if unchanged {
				grants = append(grants, grant)
			}
			blockedReason = "policy_ownership_unavailable"
			continue
		}
		if live.Name != n.key.Name || live.Project != "" && live.Project != n.key.Project {
			blockedReason = "policy_ownership_unavailable"
			continue
		}
		if pending != nil && pending.Action == journal.Rebuild && pending.NativeUUID != "" &&
			live.Config["volatile.uuid"] != pending.NativeUUID {
			continue
		}
		marker, err := journal.ReadMarker(live.Config)
		if err != nil || (marker != entry.Applied.Marker && (!inPlace || marker != pending.Marker)) {
			continue
		}
		if entry.Launch == nil && !reconcile.HeldOCIInstance(live) || entry.Launch != nil && !reconcile.OwnedOCIInstance(live) {
			continue
		}
		if !unchanged && entry.Launch == nil {
			if _, err := native.OCIArgv(ctx, live); err != nil {
				if blockedReason == "" {
					blockedReason = "policy_launch_unavailable"
				}
				continue
			}
		}
		grants = append(grants, grant)
	}
	return grants, blockedReason, nil
}

func sameOutputSelectors(a, b map[string]policy.Projection) bool {
	if len(a) != len(b) {
		return false
	}
	for key := range a {
		if _, ok := b[key]; !ok {
			return false
		}
	}
	return true
}

func (cfg BrokerPolicyConfig) valid() bool {
	return cfg.Epoch != uuid.Nil && (cfg.TCPClient != nil || filepath.IsAbs(cfg.ControlDir))
}

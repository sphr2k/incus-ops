package engine

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

var errPolicyConflict = errors.New("broker policy file is ahead of the journal or has a different identity")

type BrokerPolicyConfig struct {
	ControlDir string
	PolicyDir  string
	AckDir     string
	Epoch      uuid.UUID
}

func (cfg BrokerPolicyConfig) rpcOnly() bool {
	return cfg.ControlDir != ""
}

func (cfg BrokerPolicyConfig) enabled() bool {
	return cfg != (BrokerPolicyConfig{})
}

type policyVolumes struct {
	outgoing *os.Root
	incoming *os.Root
	lock     *os.File
	rpc      *brokercontrol.Client
}

func openPolicyVolumes(cfg BrokerPolicyConfig) (*policyVolumes, error) {
	volumes := &policyVolumes{}
	failed := true
	defer func() {
		if failed {
			_ = volumes.close()
		}
	}()
	var err error
	if cfg.rpcOnly() {
		volumes.rpc, err = brokercontrol.NewClient(filepath.Join(cfg.ControlDir, brokercontrol.SocketName))
		if err != nil {
			return nil, err
		}
		failed = false
		return volumes, nil
	}
	volumes.outgoing, err = os.OpenRoot(cfg.PolicyDir)
	if err != nil {
		return nil, errors.New("cannot open the writable broker policy volume")
	}
	volumes.incoming, err = os.OpenRoot(cfg.AckDir)
	if err != nil {
		return nil, errors.New("cannot open the read-only broker acknowledgment volume")
	}
	out, outErr := volumes.outgoing.Stat(".")
	in, inErr := volumes.incoming.Stat(".")
	if outErr != nil || inErr != nil || os.SameFile(out, in) {
		return nil, errors.New("policy and acknowledgment require distinct volume directories")
	}
	volumes.lock, err = policy.LockWriter(volumes.outgoing)
	if err != nil {
		return nil, errors.New("cannot establish exclusive broker policy publication")
	}
	failed = false
	return volumes, nil
}

func (volumes *policyVolumes) close() error {
	var err error
	if volumes.rpc != nil {
		volumes.rpc.Close()
	}
	if volumes.lock != nil {
		err = volumes.lock.Close()
	}
	for _, root := range []*os.Root{volumes.outgoing, volumes.incoming} {
		if root != nil {
			err = errors.Join(err, root.Close())
		}
	}
	return err
}

func (volumes *policyVolumes) publish(prepared journal.PolicyPublication) error {
	current, err := policy.ReadBundle(volumes.outgoing)
	switch {
	case err == nil && current.Revision == prepared.Revision:
		return nil
	case err == nil && (current.Revision.Epoch != prepared.Revision.Epoch ||
		current.Revision.Generation >= prepared.Revision.Generation):
		return errPolicyConflict
	case err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, policy.ErrMalformed):
		return err
	}
	return policy.WriteFile(volumes.outgoing, policy.BundleFile, prepared.Data, 0o644)
}

type policyStatus struct {
	Source   journal.Revision
	Revision policy.Revision
	Reason   string
	Refresh  journal.Digest
}

func (s policyStatus) DeepCopy() policyStatus { return s }

type policyExtension struct{}

func (policyExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: brokerPolicyType, DefaultNamespace: observer.Namespace}
}

type policyResource = typed.Resource[policyStatus, policyExtension]

type policyController struct {
	store     *journal.Journal
	native    policyInstanceReader
	volumes   *policyVolumes
	st        state.State
	epoch     uuid.UUID
	startupGC policy.Revision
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
	if c.volumes.rpc != nil {
		watchCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go watchBroker(watchCtx, c.volumes.rpc, updates)
	}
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

func (c *policyController) sync(ctx context.Context) policyStatus {
	active, sourceErr := readSource(ctx, c.st)
	status := policyStatus{Source: active.Revision, Reason: "policy_waiting_for_source"}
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
		if c.volumes.outgoing == nil {
			return c.volumes.rpc.ApplyPolicy(ctx, p.Data, p.Revision)
		}
		return c.volumes.publish(p)
	})
	if err != nil {
		status.Reason = "policy_publish_blocked"
		return status
	}
	status.Source = prepared.Source
	ack, err := readBrokerAck(ctx, c.volumes.rpc, c.volumes.incoming, prepared.Revision)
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
	if report, err := readBrokerRefresh(ctx, c.volumes.rpc, c.volumes.incoming, prepared.Revision); err == nil &&
		report.Current(prepared.Revision, time.Now(), brokerAckMaxAge) {
		data, _ := json.Marshal(report.Results)
		status.Refresh = journal.Hash(data)
	}
	status.Reason = "policy_acknowledged"
	if c.volumes.outgoing != nil && c.startupGC != prepared.Revision && c.volumes.retainStartupIntents(snapshot.Bundle.Bindings) == nil {
		c.startupGC = prepared.Revision
	}
	if blockedReason != "" {
		status.Reason = blockedReason
	}
	return status
}

func (c *policyController) grants(ctx context.Context, desired *graph, previous []policy.Binding) ([]policy.Binding, string, error) {
	prior := make(map[manifest.Identity]policy.Binding, len(previous))
	for _, binding := range previous {
		key := manifest.Identity{Kind: manifest.InstanceKind, Project: binding.Project, Name: binding.Instance}
		prior[key] = binding
	}
	var grants []policy.Binding
	var blockedReason string
	for _, n := range desired.nodes {
		if n.binding == nil || n.binding.Spec.Provider != policy.Doppler {
			continue
		}
		entry, err := c.store.Get(ctx, n.key)
		if err != nil {
			return nil, "", err
		}
		if entry.Applied == nil || entry.Applied.Retained {
			continue
		}
		env := make(map[string]string, len(n.binding.Spec.Env))
		for _, ref := range n.binding.Spec.Env {
			env[ref.Name] = ref.Key
		}
		files := make(map[string]string, len(n.binding.Spec.Files))
		for _, ref := range n.binding.Spec.Files {
			files[ref.Path] = ref.Key
		}
		grant := policy.Binding{
			ResourceID: entry.Applied.Marker.Resource, Project: n.key.Project, Instance: n.key.Name, Provider: policy.Doppler, Env: env, Files: files,
			Outputs: n.binding.Spec.Outputs,
		}
		if n.instance != nil && n.instance.Spec.SecretRefresh != nil && n.instance.Spec.PowerState == "Running" {
			grant.RefreshInterval, _ = time.ParseDuration(n.instance.Spec.SecretRefresh.Interval)
		}
		old := prior[n.key]
		unchanged := old.ResourceID == grant.ResourceID && old.Provider == grant.Provider &&
			maps.Equal(old.Env, grant.Env) && maps.Equal(old.Files, grant.Files) && sameOutputSelectors(old.Outputs, grant.Outputs)
		inPlace := entry.Pending != nil && (entry.Pending.Action == journal.Update || entry.Pending.Action == journal.Power) &&
			entry.Pending.Marker.Resource == grant.ResourceID
		if entry.Pending != nil && (!inPlace || !unchanged) {
			continue
		}
		live, etag, err := c.native.GetInstance(ctx, n.key.Name)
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
		marker, err := journal.ReadMarker(live.Config)
		if err != nil || (marker != entry.Applied.Marker && (!inPlace || marker != entry.Pending.Marker)) {
			continue
		}
		if entry.Launch == nil && !reconcile.HeldOCIInstance(live) || entry.Launch != nil && !reconcile.OwnedOCIInstance(live) {
			continue
		}
		if !unchanged && entry.Launch == nil {
			if _, err := c.native.OCIArgv(ctx, live); err != nil {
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

func (v *policyVolumes) retainStartupIntents(bindings []policy.Binding) error {
	active := make(map[string]bool)
	for _, binding := range bindings {
		if binding.RefreshInterval > 0 {
			active[policy.StartupFile(binding.ID)] = true
		}
	}
	dir, err := v.outgoing.Open(".")
	if err != nil {
		return err
	}
	names, readErr := dir.Readdirnames(-1)
	if err := errors.Join(readErr, dir.Close()); err != nil {
		return err
	}
	for _, name := range names {
		binding, ok := strings.CutPrefix(name, "startup-")
		if !ok {
			continue
		}
		binding, ok = strings.CutSuffix(binding, ".json")
		if ok && policy.ValidBindingID(binding) && !active[name] {
			if err := policy.RemoveFile(v.outgoing, name); err != nil {
				return err
			}
		}
	}
	return nil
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
	return cfg.Epoch != uuid.Nil && (cfg.ControlDir == "" || filepath.IsAbs(cfg.ControlDir)) && (cfg.rpcOnly() && cfg.PolicyDir == "" && cfg.AckDir == "" || !cfg.rpcOnly() && filepath.IsAbs(cfg.PolicyDir) && filepath.IsAbs(cfg.AckDir))
}

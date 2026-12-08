package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	configIntentType = "ConfigurationIntents.incus-ops.io"
	configStatusType = "ConfigurationStatuses.incus-ops.io"
)

// ConfigurationPhase distinguishes delivery, activation, and convergence states.
type ConfigurationPhase string

const (
	ConfigPhaseAccepted          ConfigurationPhase = "accepted"
	ConfigPhaseDependencyPending ConfigurationPhase = "dependency_pending"
	ConfigPhaseStaged            ConfigurationPhase = "staged"
	ConfigPhasePublished         ConfigurationPhase = "published"
	ConfigPhaseRestartPending    ConfigurationPhase = "restart_pending"
	ConfigPhaseApplied           ConfigurationPhase = "applied"
	ConfigPhaseStale             ConfigurationPhase = "stale"
	ConfigPhaseFailed            ConfigurationPhase = "failed"
	ConfigPhaseRevoked           ConfigurationPhase = "revoked"
)

// ConfigurationIntent is the effective per-instance configuration plan owned by
// ConfigurationController. No secret bytes are ever stored in COSI state.
type ConfigurationIntent struct {
	Revision       journal.Revision
	Instance       manifest.Identity
	ConfigDigest   string
	HasRestart     bool
	HasLive        bool
	RestartAllowed bool
	Stopped        bool
	StaticPaths    []string
	SecretPaths    []string
}

func (s ConfigurationIntent) DeepCopy() ConfigurationIntent {
	s.StaticPaths = slices.Clone(s.StaticPaths)
	s.SecretPaths = slices.Clone(s.SecretPaths)
	return s
}

type configIntentExtension struct{}

func (configIntentExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: configIntentType, DefaultNamespace: observer.Namespace}
}

type configIntentResource = typed.Resource[ConfigurationIntent, configIntentExtension]

// ConfigurationStatus tracks metadata-only delivery and activation status per
// Instance incarnation. Never contains secret material.
type ConfigurationStatus struct {
	Revision       journal.Revision
	Instance       manifest.Identity
	ConfigDigest   string
	Phase          ConfigurationPhase
	RestartPending bool
	PolicyReady    bool
	Reason         string
}

func (s ConfigurationStatus) DeepCopy() ConfigurationStatus { return s }

type configStatusExtension struct{}

func (configStatusExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: configStatusType, DefaultNamespace: observer.Namespace}
}

type configStatusResource = typed.Resource[ConfigurationStatus, configStatusExtension]

// configurationController is the exclusive COSI owner of per-instance effective
// ConfigurationIntent and ConfigurationStatus. Native mounts and power/restart
// mutations remain exclusively owned by ResourceReconciler.
type configurationController struct {
	st state.State
}

func (c *configurationController) Name() string { return "ConfigurationController" }

func (c *configurationController) Inputs() []controller.Input {
	return []controller.Input{
		{Namespace: observer.Namespace, Type: sourceType, Kind: controller.InputWeak},
		{Namespace: observer.Namespace, Type: brokerPolicyType, Kind: controller.InputWeak},
		{Namespace: observer.Namespace, Type: statusType, Kind: controller.InputWeak},
		{Namespace: observer.Namespace, Type: observer.InstanceType, Kind: controller.InputWeak},
	}
}

func (c *configurationController) Outputs() []controller.Output {
	return []controller.Output{
		{Type: configIntentType, Kind: controller.OutputExclusive},
		{Type: configStatusType, Kind: controller.OutputExclusive},
	}
}

func (c *configurationController) Run(ctx context.Context, r controller.Runtime, _ *zap.Logger) error {
	for ctx.Err() == nil {
		if err := c.reconcileAll(ctx, r); err != nil {
			return err
		}
		r.ResetRestartBackoff()
		select {
		case <-ctx.Done():
			return nil
		case <-r.EventCh():
		}
	}
	return nil
}

func (c *configurationController) reconcileAll(ctx context.Context, r controller.Runtime) error {
	active, err := readSource(ctx, c.st)
	if state.IsNotFoundError(err) || (err == nil && active.graph == nil) {
		return nil
	}
	if err != nil {
		return err
	}

	policyAcked := false
	if item, err := c.st.Get(ctx, metadata(brokerPolicyType, brokerPolicyID)); err == nil {
		ps := item.(*policyResource).TypedSpec()
		policyAcked = ps.Source == active.Revision && ps.Reason == "policy_acknowledged"
	}

	desiredIDs := make(map[resource.ID]bool)
	for id, n := range active.graph.nodes {
		if n.instance == nil || n.config == nil {
			continue
		}
		desiredIDs[id] = true
		intent := buildConfigurationIntent(active.Revision, n)
		status := c.evaluateStatus(ctx, active, n, intent, policyAcked)

		intentRes := typed.NewResource[ConfigurationIntent, configIntentExtension](metadata(configIntentType, id), ConfigurationIntent{})
		if err := r.Modify(ctx, intentRes, func(res resource.Resource) error {
			*res.(*configIntentResource).TypedSpec() = intent
			return nil
		}); err != nil {
			return err
		}
		statusRes := typed.NewResource[ConfigurationStatus, configStatusExtension](metadata(configStatusType, id), ConfigurationStatus{})
		if err := r.Modify(ctx, statusRes, func(res resource.Resource) error {
			*res.(*configStatusResource).TypedSpec() = status
			return nil
		}); err != nil {
			return err
		}
	}

	// Clean up stale intents/statuses for removed instances or detached configurations.
	for _, kind := range []resource.Type{configIntentType, configStatusType} {
		list, err := c.st.List(ctx, resource.NewMetadata(observer.Namespace, kind, "", resource.VersionUndefined))
		if err != nil {
			continue
		}
		for _, item := range list.Items {
			if !desiredIDs[item.Metadata().ID()] {
				_ = r.Destroy(ctx, item.Metadata())
			}
		}
	}
	return nil
}

func buildConfigurationIntent(rev journal.Revision, n node) ConfigurationIntent {
	cfg := n.config
	var staticPaths, secretPaths []string
	hasRestart := len(cfg.StaticEnv) > 0
	hasLive := false
	for _, sf := range cfg.StaticFiles {
		staticPaths = append(staticPaths, sf.Target)
		if sf.Activation == policy.ActivationLive {
			hasLive = true
		} else {
			hasRestart = true
		}
	}
	for _, sf := range cfg.SecretFiles {
		secretPaths = append(secretPaths, sf.Target)
		if sf.Activation == policy.ActivationLive {
			hasLive = true
		} else {
			hasRestart = true
		}
	}
	if cfg.Binding != nil {
		if cfg.Binding.HasRestart {
			hasRestart = true
		}
		if cfg.Binding.HasLive {
			hasLive = true
		}
	}
	slices.Sort(staticPaths)
	slices.Sort(secretPaths)

	// Compute opaque metadata-only config digest (never contains secret values).
	summary := struct {
		StaticEnv   map[string]string
		StaticPaths []string
		SecretPaths []string
		HasRestart  bool
		HasLive     bool
		Selectors   map[string]string
	}{
		StaticEnv:   cfg.StaticEnv,
		StaticPaths: staticPaths,
		SecretPaths: secretPaths,
		HasRestart:  hasRestart,
		HasLive:     hasLive,
	}
	if cfg.Binding != nil {
		summary.Selectors = make(map[string]string, len(cfg.Binding.Env)+len(cfg.Binding.Files))
		maps.Copy(summary.Selectors, cfg.Binding.Env)
		maps.Copy(summary.Selectors, cfg.Binding.Files)
	}
	raw, _ := json.Marshal(summary)
	sum := sha256.Sum256(raw)

	allowRestart := n.instance.Spec.AllowRestart != nil && *n.instance.Spec.AllowRestart
	return ConfigurationIntent{
		Revision:       rev,
		Instance:       n.key,
		ConfigDigest:   hex.EncodeToString(sum[:]),
		HasRestart:     hasRestart,
		HasLive:        hasLive,
		RestartAllowed: allowRestart,
		Stopped:        n.instance.Spec.PowerState == "Stopped",
		StaticPaths:    staticPaths,
		SecretPaths:    secretPaths,
	}
}

func (c *configurationController) evaluateStatus(
	ctx context.Context,
	active sourceSpec,
	n node,
	intent ConfigurationIntent,
	policyAcked bool,
) ConfigurationStatus {
	status := ConfigurationStatus{
		Revision:     active.Revision,
		Instance:     n.key,
		ConfigDigest: intent.ConfigDigest,
		PolicyReady:  policyAcked || n.binding == nil,
	}
	if !active.Fresh {
		status.Phase = ConfigPhaseStale
		status.Reason = "source_unverified"
		return status
	}
	if n.binding != nil && !policyAcked {
		status.Phase = ConfigPhaseDependencyPending
		status.Reason = "policy_waiting_for_ack"
		return status
	}
	if intent.Stopped {
		status.Phase = ConfigPhaseStaged
		status.Reason = "instance_stopped"
		return status
	}
	if item, err := c.st.Get(ctx, metadata(statusType, nativeID(n.key))); err == nil {
		action := item.(*statusResource).TypedSpec()
		if action.Revision == active.Revision {
			switch {
			case action.Reason == "secret_binding_revoked":
				status.Phase = ConfigPhaseRevoked
				status.Reason = action.Reason
				return status
			case action.Reason == "secret_binding_restart_disabled":
				status.Phase = ConfigPhaseRestartPending
				status.RestartPending = true
				status.Reason = action.Reason
				return status
			case action.Ready:
				status.Phase = ConfigPhasePublished
				status.Reason = action.Reason
				return status
			case action.Reason != "":
				status.Phase = ConfigPhaseFailed
				status.Reason = action.Reason
				return status
			}
		}
	}
	if intent.HasRestart && !intent.RestartAllowed {
		status.Phase = ConfigPhaseRestartPending
		status.RestartPending = true
		status.Reason = "restart_not_authorized"
		return status
	}
	status.Phase = ConfigPhaseAccepted
	return status
}

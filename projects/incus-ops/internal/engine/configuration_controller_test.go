package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestConfigurationControllerTracksPhasesWithoutLeakingSecrets(t *testing.T) {
	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())
	rev := journal.Revision{Commit: strings.Repeat("a", 40), Generation: 1}
	key := manifest.Identity{Kind: manifest.InstanceKind, Project: "prod", Name: "app"}
	allowFalse := false

	n := node{
		key: key,
		instance: &manifest.Instance{
			Metadata: manifest.Metadata{Project: "prod", Name: "app"},
			Spec: manifest.InstanceSpec{
				PowerState:   "Running",
				AllowRestart: &allowFalse,
			},
		},
		config: &manifest.CompiledInstanceConfig{
			StaticEnv: map[string]string{"LOG_LEVEL": "info"},
			SecretFiles: []manifest.SecretMountProjection{
				{Target: "/etc/app/tls", Activation: policy.ActivationLive, IsTree: true},
			},
			Binding: &manifest.InstanceBinding{
				Project:    "prod",
				Instance:   "app",
				Provider:   policy.Doppler,
				Env:        map[string]string{"DB_PASSWORD": "s_abc"},
				HasRestart: true,
				HasLive:    true,
			},
		},
		binding: &manifest.InstanceBinding{
			Project:    "prod",
			Instance:   "app",
			Provider:   policy.Doppler,
			Env:        map[string]string{"DB_PASSWORD": "s_abc"},
			HasRestart: true,
			HasLive:    true,
		},
	}

	ctrl := &configurationController{st: st}
	active := sourceSpec{Revision: rev, Fresh: true, graph: &graph{nodes: map[string]node{nativeID(key): n}}}

	// 1. Before policy ACK: dependency_pending.
	intent := buildConfigurationIntent(rev, n)
	if !intent.HasRestart || !intent.HasLive || intent.RestartAllowed {
		t.Fatalf("unexpected intent flags: %+v", intent)
	}
	status := ctrl.evaluateStatus(ctx, active, n, intent, false)
	if status.Phase != ConfigPhaseDependencyPending {
		t.Fatalf("expected dependency_pending before policy ACK, got %+v", status)
	}

	// 2. After policy ACK with allowRestart=false and Restart config: restart_pending.
	status = ctrl.evaluateStatus(ctx, active, n, intent, true)
	if status.Phase != ConfigPhaseRestartPending || !status.RestartPending {
		t.Fatalf("expected restart_pending when allowRestart=false, got %+v", status)
	}

	// 3. Stopped instance: staged (never starts solely for config).
	n.instance.Spec.PowerState = "Stopped"
	intentStopped := buildConfigurationIntent(rev, n)
	status = ctrl.evaluateStatus(ctx, active, n, intentStopped, true)
	if status.Phase != ConfigPhaseStaged {
		t.Fatalf("expected staged for stopped instance, got %+v", status)
	}

	// 4. Stale source: stale.
	active.Fresh = false
	status = ctrl.evaluateStatus(ctx, active, n, intentStopped, true)
	if status.Phase != ConfigPhaseStale {
		t.Fatalf("expected stale when source unverified, got %+v", status)
	}

	// 5. Revoked action status: revoked.
	active.Fresh = true
	n.instance.Spec.PowerState = "Running"
	intentRunning := buildConfigurationIntent(rev, n)
	_ = st.Create(ctx, typed.NewResource[actionStatus, statusExtension](
		metadata(statusType, nativeID(key)),
		actionStatus{Revision: rev, Reason: "secret_binding_revoked"},
	))
	status = ctrl.evaluateStatus(ctx, active, n, intentRunning, true)
	if status.Phase != ConfigPhaseRevoked {
		t.Fatalf("expected revoked status, got %+v", status)
	}
}

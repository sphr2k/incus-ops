package engine

import (
	"context"
	"net"
	"strconv"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
)

const healthType = "InstanceHealth.incus-ops.io"

type healthSpec struct {
	Mode       string
	Status     string
	Revision   journal.Revision
	ObservedAt time.Time
}

type healthResource = typed.Resource[healthSpec, healthExtension]
type healthExtension struct{}

func (healthExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: healthType}
}

func (h healthSpec) DeepCopy() healthSpec { return h }

type healthController struct {
	st     state.State
	client *incusapi.Client
	owner  uuid.UUID
}

func (h *healthController) Name() string               { return "InstanceHealthController" }
func (h *healthController) Inputs() []controller.Input { return nil }
func (h *healthController) Outputs() []controller.Output {
	return []controller.Output{{Type: healthType, Kind: controller.OutputExclusive}}
}

func (h *healthController) Run(ctx context.Context, rt controller.Runtime, _ *zap.Logger) error {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if err := h.sample(ctx, rt); err != nil {
			return err
		}
		rt.ResetRestartBackoff()
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (h *healthController) sample(ctx context.Context, rt controller.Runtime) error {
	active, err := readSource(ctx, h.st)
	if state.IsNotFoundError(err) {
		return nil
	}
	if err != nil || active.graph == nil {
		return err
	}
	targets := make(map[resource.ID]node)
	for id, n := range active.graph.nodes {
		if n.instance != nil && n.instance.Spec.Health != nil && n.instance.Spec.Health.Mode != "Disabled" {
			targets[id] = n
		}
	}
	var live map[string]api.Instance
	if active.usable() && len(targets) > 0 {
		inventoryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		instances, err := h.client.ListInstances(inventoryCtx)
		cancel()
		if err == nil {
			live = make(map[string]api.Instance, len(instances))
			for _, instance := range instances {
				live[instance.Name] = instance
			}
		}
	}
	// Publish observations first. Network probes have independent dial
	// deadlines and cannot exhaust the inventory deadline or delay this pass.
	for id, n := range targets {
		if n.instance.Spec.Health.Mode != "TCP" {
			if err := publishHealth(ctx, rt, id, h.checkRevision(ctx, active.Revision, n, live)); err != nil {
				return err
			}
		}
	}
	for id, n := range targets {
		if n.instance.Spec.Health.Mode == "TCP" {
			if err := publishHealth(ctx, rt, id, h.checkRevision(ctx, active.Revision, n, live)); err != nil {
				return err
			}
		}
	}
	existing, err := rt.List(ctx, metadata(healthType, ""))
	if err != nil {
		return err
	}
	for _, item := range existing.Items {
		if _, keep := targets[item.Metadata().ID()]; !keep {
			if err := rt.Destroy(ctx, item.Metadata()); err != nil {
				return err
			}
		}
	}
	return nil
}

func publishHealth(ctx context.Context, rt controller.Runtime, id resource.ID, health healthSpec) error {
	value := typed.NewResource[healthSpec, healthExtension](metadata(healthType, id), healthSpec{})
	return rt.Modify(ctx, value, func(value resource.Resource) error {
		*value.(*healthResource).TypedSpec() = health
		return nil
	})
}

func (h *healthController) checkRevision(ctx context.Context, rev journal.Revision, n node, live map[string]api.Instance) healthSpec {
	report := h.check(ctx, n, live)
	report.Revision, report.ObservedAt = rev, time.Now().UTC()
	return report
}

func (h *healthController) check(ctx context.Context, n node, live map[string]api.Instance) healthSpec {
	spec := n.instance.Spec
	mode := spec.Health.Mode
	status := healthSpec{Mode: mode, Status: "Unknown"}
	if live == nil || ctx.Err() != nil {
		return status
	}
	instance, exists := live[n.key.Name]
	if !exists || instance.StatusCode != api.Running {
		status.Status = "Down"
		return status
	}
	if mode == "TCP" {
		nic := instance.ExpandedDevices["eth0"]
		marker, err := journal.ReadMarker(instance.Config)
		if err != nil || marker.Controller != h.owner || nic["network"] != spec.NetworkRef.Name ||
			nic["ipv4.address"] != spec.IPv4Address {
			return status
		}
		status.Status = tcpHealth(ctx, spec.IPv4Address, spec.Health.Port)
		return status
	}
	status.Status = "Up"
	return status
}

func tcpHealth(ctx context.Context, address string, port uint16) string {
	address = net.JoinHostPort(address, strconv.Itoa(int(port)))
	connection, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp4", address)
	if err != nil {
		return "Down"
	}
	_ = connection.Close()
	return "Up"
}

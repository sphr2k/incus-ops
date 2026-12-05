package engine

import (
	"context"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
)

const networkPrefix = "Network///"

func networkID(name string) resource.ID { return networkPrefix + name }

func (q *workQueue) reconcileNetwork(ctx context.Context, id resource.ID, active sourceSpec) error {
	desired, exists := active.graph.networks[strings.TrimPrefix(id, networkPrefix)]
	if !exists {
		return nil
	}
	if active.graph.managementPending() {
		return errManagementUnavailable
	}
	if !active.Fresh {
		return errDependency
	}
	if !q.apply {
		return errPaused
	}
	if q.native == nil {
		return incusapi.ErrManagedNetwork
	}
	if err := q.checkProject(ctx, active); err != nil {
		return err
	}
	guard := func() error {
		current, err := readSource(ctx, q.st)
		if err != nil || !current.Fresh || current.Revision != active.Revision || current.graph == nil {
			return journal.ErrStale
		}
		return nil
	}
	return q.native.EnsureNetwork(ctx, desired, q.controller, guard)
}

func (q *workQueue) checkNetwork(ctx context.Context, active sourceSpec, n node) error {
	if n.instance == nil || n.instance.Spec.NetworkRef == nil {
		return nil
	}
	network, exists := active.graph.networks[n.instance.Spec.NetworkRef.Name]
	if !exists || q.native == nil {
		return incusapi.ErrManagedNetwork
	}
	return q.native.CheckNetworkAttachment(ctx, network, q.controller)
}

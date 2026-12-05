package engine

import (
	"context"
	"reflect"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
)

const networkPrefix = "Network///"

func networkID(name string) resource.ID { return networkPrefix + name }

func (q *workQueue) reconcileNetwork(ctx context.Context, id resource.ID, active sourceSpec) error {
	name := strings.TrimPrefix(id, networkPrefix)
	desired, exists := active.graph.networks[name]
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
	if ref := desired.Spec.UplinkRef; ref != nil {
		uplink, exists := active.graph.networks[ref.Name]
		if !exists || !q.native.NetworkReady(ctx, uplink, q.controller) {
			return errDependency
		}
	}
	return q.native.EnsureNetwork(ctx, desired, q.controller, func() error {
		current, err := readSource(ctx, q.st)
		if err != nil || !current.Fresh || current.Revision != active.Revision || current.graph == nil {
			return journal.ErrStale
		}
		if network, ok := current.graph.networks[name]; !ok || !reflect.DeepEqual(network, desired) {
			return journal.ErrStale
		}
		return nil
	})
}

package engine

import (
	"context"
	"strings"

	"github.com/cosi-project/runtime/pkg/resource"

	"github.com/sphr2k/incus-ops/internal/incusapi"
)

const networkPrefix = "Network///"

func networkID(name string) resource.ID { return networkPrefix + name }

// reconcileNetwork verifies a referenced network. OpenTofu provisions
// networks; incus-ops never writes them.
func (q *workQueue) reconcileNetwork(ctx context.Context, id resource.ID, active sourceSpec) error {
	name := strings.TrimPrefix(id, networkPrefix)
	desired, exists := active.graph.networks[name]
	if !exists {
		return nil
	}
	if !active.Fresh {
		return errDependency
	}
	if q.native == nil || !q.native.NetworkReady(ctx, desired) {
		return incusapi.ErrManagedNetwork
	}
	return nil
}

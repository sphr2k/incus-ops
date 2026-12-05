package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/management"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

// ServeManagementReadback exposes only the identity of a healthy role pair
// to consumers of the private, read-only socket volume.
func (r *Runtime) ServeManagementReadback(ctx context.Context, owner uuid.UUID, identity string, log io.Writer) func() {
	return telemetry.StartReadSocket(ctx, manifest.ManagementReadbackSocket, "/management", "application/json",
		func(ctx context.Context) ([]byte, error) {
			instances, err := r.client.ListInstances(ctx)
			if err != nil {
				return nil, err
			}
			if !management.RolesReady(instances, owner, identity) {
				return nil, errors.New("management roles are not ready")
			}
			return json.Marshal(struct {
				Identity string `json:"identity"`
			}{Identity: identity})
		}, log)
}

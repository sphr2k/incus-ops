package incusapi

import (
	"context"
	"errors"
	"maps"
	"net/http"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

const networkOwnerKey = "user.incus-ops.network-owner"

var ErrManagedNetwork = errors.New("declared network unavailable or changed")

// EnsureNetwork creates an owned bridge or verifies an explicitly external
// network. Existing networks and their attachments are never modified.
func (w *Writer) EnsureNetwork(ctx context.Context, desired manifest.Network, owner uuid.UUID, guard func() error) error {
	fields := desired.Spec.Incus
	native := w.server.WithContext(ctx).UseProject(fields.Project)
	live, _, err := native.GetNetwork(desired.Metadata.Name)
	if api.StatusErrorCheck(err, http.StatusNotFound) && desired.Spec.ManagementPolicy == manifest.ManagedNetwork {
		if owner == uuid.Nil || guard == nil || fields.Project != api.ProjectDefaultName || fields.Type != "bridge" {
			return ErrManagedNetwork
		}
		if err := guard(); err != nil {
			return err
		}
		config := make(api.ConfigMap)
		maps.Copy(config, fields.Config)
		config[networkOwnerKey] = owner.String()
		createErr := native.CreateNetwork(api.NetworksPost{Name: desired.Metadata.Name, Type: fields.Type,
			NetworkPut: api.NetworkPut{Config: config}})
		live, _, err = native.GetNetwork(desired.Metadata.Name)
		if err != nil || !networkMatches(live, desired, owner) {
			return errors.Join(ErrManagedNetwork, createErr)
		}
	}
	if err != nil || !networkMatches(live, desired, owner) {
		return ErrManagedNetwork
	}
	return nil
}

// CheckNetworkAttachment reads through the consumer's project and checks its
// effective scope before a dependent instance mutation.
func (w *Writer) CheckNetworkAttachment(ctx context.Context, desired manifest.Network, owner uuid.UUID) error {
	project, err := w.GetProject(ctx)
	if err != nil || project == nil || project.Name != w.Project() {
		return ErrManagedNetwork
	}
	scope, allowed := manifest.EffectiveNetworkProject(*project, desired.Metadata.Name)
	if !allowed || scope != desired.Spec.Incus.Project {
		return ErrManagedNetwork
	}
	live, _, err := w.GetNetwork(ctx, desired.Metadata.Name)
	if err != nil || !networkMatches(live, desired, owner) {
		return ErrManagedNetwork
	}
	return nil
}

func networkMatches(live *api.Network, desired manifest.Network, owner uuid.UUID) bool {
	if live == nil || live.Name != desired.Metadata.Name || live.Type != desired.Spec.Incus.Type ||
		!live.Managed || live.Status != api.NetworkStatusCreated {
		return false
	}
	switch desired.Spec.ManagementPolicy {
	case manifest.ExternalNetwork:
		return true
	case manifest.ManagedNetwork:
		if owner == uuid.Nil || live.Config[networkOwnerKey] != owner.String() {
			return false
		}
		for key, value := range desired.Spec.Incus.Config {
			if live.Config[key] != value {
				return false
			}
		}
		return true
	default:
		return false
	}
}

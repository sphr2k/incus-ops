package incusapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/netip"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

const (
	networkOwnerKey  = "user.incus-ops.network-owner"
	networkIntentKey = "user.incus-ops.network-intent"
)

var ErrManagedNetwork = errors.New("managed network unavailable, incompatible or not owned")

func (w *Writer) networkClient(ctx context.Context, declared manifest.Network) (*api.Network, error) {
	project := declared.Spec.Project
	if project != api.ProjectDefaultName && project != w.Project() {
		return nil, ErrManagedNetwork
	}
	live, _, err := w.server.WithContext(ctx).UseProject(project).GetNetwork(declared.Metadata.Name)
	return live, err
}

func networkIntent(declared manifest.Network) string {
	data, _ := json.Marshal(declared.Spec)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func networkMatches(live *api.Network, declared manifest.Network, owner uuid.UUID) bool {
	if live == nil || !live.Managed || live.Status != api.NetworkStatusCreated ||
		live.Name != declared.Metadata.Name || live.Type != declared.Spec.Type {
		return false
	}
	if declared.Spec.Existing {
		return true
	}
	desired := declared.NativeCreate()
	if owner == uuid.Nil || live.Config[networkOwnerKey] != owner.String() ||
		live.Config[networkIntentKey] != networkIntent(declared) || live.Description != desired.Description {
		return false
	}
	for key, value := range desired.Config {
		actual := live.Config[key]
		if actual == value {
			continue
		}
		if value == "auto" && (key == "ipv4.address" || key == "ipv6.address") {
			prefix, err := netip.ParsePrefix(actual)
			if err == nil && prefix.Addr().Is4() == (key == "ipv4.address") {
				continue
			}
		}
		return false
	}
	return true
}

// EnsureNetwork provisions a missing network or verifies its current identity.
// Network changes and adoption require a separately authorized migration.
func (w *Writer) EnsureNetwork(ctx context.Context, declared manifest.Network, owner uuid.UUID, guard func() error) error {
	live, err := w.networkClient(ctx, declared)
	if err == nil && networkMatches(live, declared, owner) {
		return nil
	}
	if w.member != "" {
		return ErrClusterMember
	}
	if !api.StatusErrorCheck(err, http.StatusNotFound) || declared.Spec.Existing || owner == uuid.Nil || guard == nil {
		return ErrManagedNetwork
	}
	if declared.Spec.Project != api.ProjectDefaultName {
		project, err := w.GetProject(ctx)
		if !w.server.HasExtension("projects_networks") || err != nil || project == nil ||
			project.Config["features.networks"] != "true" || project.Config[projectOwnerKey] != owner.String() {
			return ErrManagedNetwork
		}
	}
	client := w.server.WithContext(ctx).UseProject(declared.Spec.Project)
	if declared.Spec.Type == "ovn" && !client.HasExtension("network_type_ovn") {
		return ErrManagedNetwork
	}
	payload := declared.NativeCreate()
	payload.Config = maps.Clone(payload.Config)
	payload.Config[networkOwnerKey] = owner.String()
	payload.Config[networkIntentKey] = networkIntent(declared)
	if err := guard(); err != nil {
		return err
	}
	dispatch := client.CreateNetwork(payload)
	live, err = w.networkClient(ctx, declared)
	if err != nil || !networkMatches(live, declared, owner) {
		return errors.Join(ErrManagedNetwork, dispatch)
	}
	return nil
}

func (w *Writer) NetworkReady(ctx context.Context, declared manifest.Network, owner uuid.UUID) bool {
	live, err := w.networkClient(ctx, declared)
	return err == nil && networkMatches(live, declared, owner)
}

// NetworkUsable validates the declared network and the effective native
// network as seen from the consumer project before any dependent write.
func (w *Writer) NetworkUsable(ctx context.Context, declared manifest.Network, owner uuid.UUID) bool {
	origin, err := w.networkClient(ctx, declared)
	if err != nil || !networkMatches(origin, declared, owner) {
		return false
	}
	effective, _, err := w.GetNetwork(ctx, declared.Metadata.Name)
	return err == nil && networkMatches(effective, declared, owner) && maps.Equal(origin.Config, effective.Config)
}

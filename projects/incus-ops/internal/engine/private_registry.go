package engine

import (
	"context"
	"os"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/material"
	"github.com/sphr2k/incus-ops/internal/ocipull"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

type PrivateRegistryConfig struct {
	Fingerprint string
	Pool        string
	Network     ocipull.NetworkPolicy
}

func (cfg PrivateRegistryConfig) enabled() bool {
	return cfg.Fingerprint != "" || cfg.Pool != "" ||
		len(cfg.Network.TokenEndpoints) != 0 || len(cfg.Network.BlobOrigins) != 0
}

func (cfg PrivateRegistryConfig) valid() bool {
	return policy.ValidDigest(cfg.Fingerprint) && cfg.Pool != ""
}

// privateOCIOptions pulls private images with credentials the reconciler's
// own authority resolves. The grant comes from the policy prepared for the
// exact source revision, so a target is authorized only by accepted Git.
func privateOCIOptions(cfg PrivateRegistryConfig, store *journal.Journal, workerWriter func(context.Context) (*incusapi.Writer, error), owner, epoch uuid.UUID,
	authority *material.Authority,
) reconcile.PrivateOCI {
	grantFor := func(ctx context.Context, rev journal.Revision, target policy.RegistryTarget) (policy.RegistryGrant, error) {
		publication, err := store.PreparedPolicy(ctx, epoch)
		if err != nil {
			return policy.RegistryGrant{}, err
		}
		if publication.Source != rev || !publication.Revision.Valid() {
			return policy.RegistryGrant{}, policy.ErrRegistryCredentials
		}
		snapshot, err := policy.DecodeBundle(publication.Data)
		if err != nil || snapshot.Revision != publication.Revision {
			return policy.RegistryGrant{}, policy.ErrRegistryCredentials
		}
		for _, grant := range snapshot.Bundle.Registries {
			if grant.Target == target {
				return grant, nil
			}
		}
		return policy.RegistryGrant{}, policy.ErrRegistryCredentials
	}
	return reconcile.PrivateOCI{
		Check: func(ctx context.Context, rev journal.Revision, target policy.RegistryTarget) error {
			_, err := grantFor(ctx, rev, target)
			return err
		},
		Prepare: func(ctx context.Context, rev journal.Revision, target policy.RegistryTarget, arch string, source journal.Digest,
			guard func(context.Context) error,
		) (string, func(), error) {
			writer, err := workerWriter(ctx)
			if err != nil {
				return "", nil, err
			}
			if err := writer.LocalOCIImage(ctx, cfg.Fingerprint, "", false); err != nil {
				return "", nil, err
			}
			if err := guard(ctx); err != nil {
				return "", nil, err
			}
			grant, err := grantFor(ctx, rev, target)
			if err != nil {
				return "", nil, err
			}
			if authority == nil || grant.AuthorizeOnly {
				return "", nil, policy.ErrRegistryCredentials
			}
			credentials, err := authority.ResolveRegistryGrant(ctx, grant)
			if err != nil {
				return "", nil, policy.ErrRegistryCredentials
			}
			layout, err := ocipull.Fetch(ctx, "", target, credentials, arch, cfg.Network)
			if err != nil {
				return "", nil, err
			}
			defer func() { _ = os.RemoveAll(layout) }()
			return writer.PrepareOCIWorker(ctx, cfg.Fingerprint, cfg.Pool, owner, string(source), arch, layout, guard)
		},
		Cleanup: func(ctx context.Context, source journal.Digest, arch string) {
			if writer, err := workerWriter(ctx); err == nil {
				writer.RemovePreparedOCIWorker(ctx, cfg.Fingerprint, cfg.Pool, owner, string(source), arch)
			}
		},
	}
}

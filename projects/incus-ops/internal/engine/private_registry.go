package engine

import (
	"context"
	"os"
	"path/filepath"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/ocipull"
	"github.com/sphr2k/incus-ops/internal/policy"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

type PrivateRegistryConfig struct {
	SocketDir   string
	Fingerprint string
	Pool        string
	Network     ocipull.NetworkPolicy
}

func (cfg PrivateRegistryConfig) enabled() bool {
	return cfg.SocketDir != "" || cfg.Fingerprint != "" || cfg.Pool != "" ||
		len(cfg.Network.TokenEndpoints) != 0 || len(cfg.Network.BlobOrigins) != 0
}

func (cfg PrivateRegistryConfig) valid() bool {
	return filepath.IsAbs(cfg.SocketDir) && policy.ValidDigest(cfg.Fingerprint) && cfg.Pool != ""
}

func privateOCIOptions(cfg PrivateRegistryConfig, store *journal.Journal, writer *incusapi.Writer, owner, epoch uuid.UUID) reconcile.PrivateOCI {
	requestFor := func(ctx context.Context, rev journal.Revision, target policy.RegistryTarget) (policy.RegistryRequest, error) {
		publication, err := store.PreparedPolicy(ctx, epoch)
		if err != nil {
			return policy.RegistryRequest{}, err
		}
		if publication.Source != rev || !publication.Revision.Valid() {
			return policy.RegistryRequest{}, policy.ErrRegistryCredentials
		}
		return policy.RegistryRequest{Revision: publication.Revision, Target: target}, nil
	}
	return reconcile.PrivateOCI{
		Check: func(ctx context.Context, rev journal.Revision, target policy.RegistryTarget) error {
			request, err := requestFor(ctx, rev, target)
			if err != nil {
				return err
			}
			return policy.CheckRegistryAuthorization(ctx, cfg.SocketDir, request)
		},
		Prepare: func(ctx context.Context, rev journal.Revision, target policy.RegistryTarget, arch string, source journal.Digest,
			guard func(context.Context) error,
		) (string, func(), error) {
			if err := writer.LocalOCIImage(ctx, cfg.Fingerprint, "", false); err != nil {
				return "", nil, err
			}
			if err := guard(ctx); err != nil {
				return "", nil, err
			}
			request, err := requestFor(ctx, rev, target)
			if err != nil {
				return "", nil, err
			}
			credentials, err := policy.ResolveRegistryCredentials(ctx, cfg.SocketDir, request)
			if err != nil {
				return "", nil, err
			}
			layout, err := ocipull.Fetch(ctx, "", target, credentials, arch, cfg.Network)
			if err != nil {
				return "", nil, err
			}
			defer func() { _ = os.RemoveAll(layout) }()
			return writer.PrepareOCIWorker(ctx, cfg.Fingerprint, cfg.Pool, owner, string(source), arch, layout, guard)
		},
		Cleanup: func(ctx context.Context, source journal.Digest, arch string) {
			writer.RemovePreparedOCIWorker(ctx, cfg.Fingerprint, cfg.Pool, owner, string(source), arch)
		},
	}
}

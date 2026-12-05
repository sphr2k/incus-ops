package reconcile

import (
	"context"
	"errors"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// PrivateOCI separates policy authorization from credential retrieval so
// reusing a confirmed native image does not contact the provider.
type PrivateOCI struct {
	Check   func(context.Context, journal.Revision, policy.RegistryTarget) error
	Prepare func(context.Context, journal.Revision, policy.RegistryTarget, string, journal.Digest, func(context.Context) error) (string, func(), error)
	Cleanup func(context.Context, journal.Digest, string)
}

func (a *Applier) stagePrivateOCI(ctx context.Context, key manifest.Identity, rev journal.Revision, native api.InstanceSource,
	source journal.Digest, architecture string, target policy.RegistryTarget,
) (string, error) {
	options := a.options.PrivateOCI
	if options.Check == nil || options.Prepare == nil || target.Project != key.Project ||
		native.Protocol != "oci" || native.Server != target.Registry || native.Alias != target.Repository+"@"+target.Digest {
		return "", incusapi.ErrOCIImage
	}
	imageKey, err := digest([]string{"private-oci-v1", key.Project, architecture, string(source)})
	if err != nil {
		return "", err
	}
	fingerprint, err := a.stageArtifact(ctx, key, rev, imageKey, stagedArtifact{
		root: "rootfs.tar.gz",
		check: func(ctx context.Context) error {
			if err := a.native.CheckDiskImageProject(ctx, architecture); err != nil {
				return err
			}
			return options.Check(ctx, rev, target)
		},
		verify: func(ctx context.Context, fingerprint string) error {
			return a.native.LocalOCIImage(ctx, fingerprint, architecture, true)
		},
		prepare: func(ctx context.Context, guard func(context.Context) error) (string, func(), error) {
			return options.Prepare(ctx, rev, target, architecture, imageKey, guard)
		},
		submit: a.native.SubmitOCIImage,
		cleanup: func(ctx context.Context) {
			if options.Cleanup != nil {
				options.Cleanup(ctx, imageKey, architecture)
			}
		},
	})
	if err != nil {
		return "", errors.Join(incusapi.ErrOCIImage, err)
	}
	return fingerprint, nil
}

func (a *Applier) privateOCIAdmission(rev journal.Revision, target *policy.RegistryTarget) func(context.Context) error {
	if target == nil {
		return nil
	}
	return func(ctx context.Context) error {
		if a.options.PrivateOCI.Check == nil {
			return incusapi.ErrOCIImage
		}
		if err := a.options.PrivateOCI.Check(ctx, rev, *target); err != nil {
			return errors.Join(incusapi.ErrOCIImage, err)
		}
		return nil
	}
}

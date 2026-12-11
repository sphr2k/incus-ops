package incusapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/initartifact"
)

// LaunchVolume names one launch volume and the owner and mode of its root.
type LaunchVolume struct {
	Name     string
	UID, GID uint32
	Mode     int
}

// Architecture is the server's primary architecture in Incus naming, the
// first one /1.0 reports. For a member writer it is that member's.
func (c *Client) Architecture() string {
	if len(c.architectures) == 0 {
		return ""
	}
	return c.architectures[0]
}

// EnsureLaunchVolumes creates each missing launch volume on the writer's
// member as bootstrap does on the reconciler's own: with the bootstrap owner
// and identity markers and security.shifted, and its root with the given
// owner and mode. It then verifies every volume. An existing volume keeps the
// identity of the release that created it but must carry the same owner; its
// root is corrected only while no instance uses the volume.
func (w *Writer) EnsureLaunchVolumes(ctx context.Context, pool string, owner uuid.UUID, identity string, volumes []LaunchVolume) error {
	if !ociFingerprint.MatchString(identity) {
		return ErrBootstrapResource
	}
	for _, spec := range volumes {
		if spec.Mode&^07777 != 0 {
			return ErrBootstrapResource
		}
		var volume BootstrapVolume
		_, _, err := w.GetCustomVolume(ctx, pool, spec.Name)
		switch {
		case api.StatusErrorCheck(err, http.StatusNotFound):
			volume, err = w.BootstrapVolume(ctx, pool, spec.Name, owner, identity, true)
		case err != nil:
			return fmt.Errorf("read launch volume %s: %w", spec.Name, errors.Join(ErrBootstrapResource, err))
		default:
			volume, err = w.RetainedBootstrapVolume(ctx, pool, spec.Name, owner)
		}
		if err == nil {
			err = volume.Directory(ctx, "/", spec.UID, spec.GID, spec.Mode)
		}
		if err != nil {
			return fmt.Errorf("prepare launch volume %s: %w", spec.Name, err)
		}
	}
	return nil
}

// neverStartedKey is the marker of a started instance. Incus records it in
// the instance's onStart hook on every start of a container or VM and only
// rewrites it on stop, so its absence proves that the instance never ran.
// Only a client of the Incus API can change it, not the guest.
const neverStartedKey = "volatile.last_state.power"

// ReadReleaseInit reads the init executable of the writer's member's
// platform from instance, a management container of the pinned release on
// that member, owned by owner, that is stopped and has never been started.
// Only then do its files prove the image's content: root in a running or
// once-started container could rewrite both the executable and its packaged
// digest. The intended flow is to create the member's broker, read its init,
// record the digest for (fingerprint, architecture) and only then start it.
//
// fingerprint must come from ImportOCIImage of the pinned release reference
// on that member, never from the container's own volatile.base_image. The
// container must have been created from it, a local OCI image of the
// member's architecture, and the executable must match the digest packaged
// in the same image. Nothing runs in the guest. It returns the architecture
// and the verified bytes.
func (w *Writer) ReadReleaseInit(ctx context.Context, instance string, owner uuid.UUID, fingerprint string) (string, []byte, error) {
	architecture := w.Architecture()
	if architecture == "" || owner == uuid.Nil || !ociFingerprint.MatchString(fingerprint) {
		return "", nil, initartifact.ErrArtifact
	}
	before, err := w.releaseInstance(ctx, instance, owner, fingerprint, architecture)
	if err != nil {
		return "", nil, err
	}
	if err := w.LocalOCIImage(ctx, fingerprint, architecture, true); err != nil {
		return "", nil, errors.Join(initartifact.ErrArtifact, err)
	}
	binary, err := w.readInit(ctx, instance)
	if err != nil {
		return "", nil, err
	}
	// A start during the reads would leave the start marker behind, and a
	// replacement would carry another volatile.uuid: rechecking both proves
	// that the files were read from the never-started incarnation above.
	after, err := w.releaseInstance(ctx, instance, owner, fingerprint, architecture)
	if err != nil {
		return "", nil, err
	}
	if after.Config["volatile.uuid"] != before.Config["volatile.uuid"] {
		return "", nil, initartifact.ErrArtifact
	}
	return architecture, binary, nil
}

func (w *Writer) releaseInstance(ctx context.Context, name string, owner uuid.UUID, fingerprint, architecture string) (*api.Instance, error) {
	live, _, err := w.GetInstance(ctx, name)
	if err != nil {
		return nil, errors.Join(initartifact.ErrArtifact, err)
	}
	if live == nil || live.Name != name || live.Type != string(api.InstanceTypeContainer) || live.StatusCode != api.Stopped ||
		live.Architecture != architecture || live.Config["volatile.base_image"] != fingerprint || live.Config["volatile.uuid"] == "" ||
		live.Config[BootstrapOwnerKey] != owner.String() || !ociFingerprint.MatchString(live.Config[BootstrapIdentityKey]) {
		return nil, initartifact.ErrArtifact
	}
	if _, started := live.Config[neverStartedKey]; started {
		return nil, initartifact.ErrArtifact
	}
	return live, nil
}

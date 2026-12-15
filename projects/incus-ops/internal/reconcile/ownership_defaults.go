package reconcile

import (
	"context"
	"errors"
	"maps"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

// InstanceDefaults contains the local and effective OCI defaults after applying
// the selected profile list.
type InstanceDefaults struct {
	Local     api.ConfigMap
	effective api.ConfigMap
}

func (d InstanceDefaults) withProcessIdentity(config *map[string]string) *map[string]string {
	if d.effective == nil {
		return config
	}
	out := make(map[string]string)
	if config != nil {
		maps.Copy(out, *config)
	}
	for _, key := range []string{"oci.uid", "oci.gid"} {
		if out[key] == "" && d.effective[key] != "" {
			out[key] = d.effective[key]
		}
	}
	return &out
}

// InstanceImageDefaults identifies native OCI defaults for omitted local process
// settings. A selected profile supplies the effective default ahead of the image.
func InstanceImageDefaults(ctx context.Context, native *incusapi.Client, live *api.Instance,
	desired manifest.InstanceFields, launchIdentity bool,
) (InstanceDefaults, error) {
	if !OwnedOCIInstance(live) {
		return InstanceDefaults{}, nil
	}
	fingerprint := live.Config["volatile.base_image"]
	if native == nil || !hexDigest(fingerprint) {
		return InstanceDefaults{}, nil
	}
	var wanted map[string]string
	if desired.Config != nil {
		wanted = *desired.Config
	}
	needsDefaults := launchIdentity && (wanted["oci.uid"] == "" || wanted["oci.gid"] == "")
	for key := range live.Config {
		if ownership.OCIProcessKey(key) && wanted[key] == "" {
			needsDefaults = true
			break
		}
	}
	if !needsDefaults {
		return InstanceDefaults{}, nil
	}

	image, err := native.OCIImageDefaults(ctx, fingerprint)
	if errors.Is(err, incusapi.ErrOCIImageMissing) && !launchIdentity {
		// Incus can remove an imported image while its root remains usable.
		// Leave omitted process settings intact until defaults can be read.
		// Never guess the identity used to deliver secret files.
		return InstanceDefaults{}, nil
	}
	if err != nil {
		return InstanceDefaults{}, errors.Join(ErrRead, err)
	}
	defaults := InstanceDefaults{Local: maps.Clone(image), effective: image}
	for _, name := range ownership.InstanceProfiles(*live, desired) {
		profile, _, err := native.GetProfile(ctx, name)
		if err != nil || profile == nil {
			return InstanceDefaults{}, errors.Join(ErrRead, err)
		}
		for key, value := range profile.Config {
			if ownership.OCIProcessKey(key) && value != "" {
				// The profile remains effective after removing the local key.
				delete(defaults.Local, key)
				defaults.effective[key] = value
			}
		}
	}
	return defaults, nil
}

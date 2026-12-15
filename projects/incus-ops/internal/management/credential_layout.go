package management

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// The management credentials move to the fixed layout of ADR-044. A handoff
// from a release that declares them in IncusOps copies the files while the
// old reconciler still runs, then mounts the layout read-only in the
// reconciler and rewrites its credential arguments. The declaration is the
// migration source only. A role that has moved hashes as the legacy form that
// the declaration reproduces, so a staged plan of the previous release still
// identifies it.
const credentialFileLimit = 1 << 20

// fixedCredentials are the reconciler's credential flags and the layout file
// that each names.
var fixedCredentials = []struct{ flag, file string }{
	{"-client-cert", manifest.IncusClientCertFile},
	{"-client-key", manifest.IncusClientKeyFile},
	{gitTokenFlag, manifest.GitTokenFile},
}

const gitTokenFlag = "-token-file"

// fixedCredentialDevice is the reconciler's read-only mount of the layout.
func fixedCredentialDevice(pool string) map[string]string {
	return map[string]string{"type": "disk", "pool": pool, "source": manifest.CredentialsVolume,
		"path": manifest.CredentialsMount, "readonly": "true"}
}

// onCredentialRoot reports whether a device mounts at or below the
// credential root, the place of every legacy credential mount.
func onCredentialRoot(device map[string]string) bool {
	return device["path"] == manifest.CredentialsMount || strings.HasPrefix(device["path"], manifest.CredentialsMount+"/")
}

// flagIndex returns the index of a flag that argv carries once, after the
// binary, mode and subcommand, followed by its value.
func flagIndex(argv []string, flag string) (int, bool) {
	i := slices.Index(argv, flag)
	return i, i >= 3 && i+1 < len(argv) && !slices.Contains(argv[i+2:], flag)
}

// splitCredentialPath splits a legacy credential path into its volume and the
// clean absolute file path inside the volume.
func splitCredentialPath(target string) (string, string, bool) {
	rest, ok := strings.CutPrefix(target, manifest.CredentialsMount+"/")
	if !ok {
		return "", "", false
	}
	volume, file, ok := strings.Cut(rest, "/")
	if !ok || volume == "" || file == "" || path.Clean("/"+file) != "/"+file {
		return "", "", false
	}
	return volume, "/" + file, true
}

// legacyFile names the file that a legacy SecretProvider reference reads: the
// volume of its localFile provider and the path inside that volume.
func legacyFile(set manifest.Set, ref manifest.DirectSecretRef) (string, string, error) {
	project := set.IncusOps.Metadata.Project
	for _, provider := range set.Providers {
		if provider.Metadata.Project == project && provider.Metadata.Name == ref.Provider && provider.Spec.LocalFile != nil {
			local := provider.Spec.LocalFile
			return local.Volume, path.Join("/", local.Directory, ref.Key), nil
		}
	}
	return "", "", errUpgrade
}

// legacyCredentials returns the credential paths that the legacy declaration
// gives the reconciler, keyed by flag, and the volumes they live on.
func legacyCredentials(set manifest.Set) (map[string]string, []string, error) {
	creds := set.IncusOps.Spec.Credentials
	if creds == nil {
		return nil, nil, nil
	}
	refs := map[string]manifest.DirectSecretRef{"-client-cert": creds.IncusClientCertificate, "-client-key": creds.IncusClientKey}
	if creds.GitToken != nil {
		refs[gitTokenFlag] = *creds.GitToken
	}
	paths := make(map[string]string, len(refs))
	volumes := map[string]bool{}
	for flag, ref := range refs {
		volume, file, err := legacyFile(set, ref)
		if err != nil {
			return nil, nil, err
		}
		paths[flag] = path.Join(manifest.CredentialsMount, volume, file)
		volumes[volume] = true
	}
	return paths, slices.Sorted(maps.Keys(volumes)), nil
}

// migrateCredentials returns the role in the fixed layout: the reconciler
// mounts the layout read-only and names its files, every legacy credential
// mount is removed, and the broker mounts none of the credentials. It is
// idempotent.
func migrateCredentials(mode string, argv []string, devices api.DevicesMap, set manifest.Set) ([]string, api.DevicesMap, error) {
	devices = cloneDevices(devices)
	pool := rolePool(devices)
	if pool == "" || mode != "reconcile" && mode != "broker" {
		return nil, nil, errUpgrade
	}
	if device, taken := devices[manifest.CredentialsVolume]; taken && !onCredentialRoot(device) {
		// The name is a device of another purpose.
		return nil, nil, errUpgrade
	}
	for name, device := range devices {
		if onCredentialRoot(device) {
			delete(devices, name)
		}
	}
	if mode == "broker" {
		return argv, devices, nil
	}
	paths, _, err := legacyCredentials(set)
	if err != nil {
		return nil, nil, err
	}
	argv = slices.Clone(argv)
	for _, credential := range fixedCredentials {
		i, ok := flagIndex(argv, credential.flag)
		if !ok {
			if _, declared := paths[credential.flag]; declared || credential.flag != gitTokenFlag {
				return nil, nil, errUpgrade
			}
			continue
		}
		argv[i+1] = manifest.CredentialPath(credential.file)
	}
	if !namesCredentialRoot(argv) {
		if slices.Contains(argv, credentialsArg) {
			return nil, nil, errUpgrade
		}
		argv = append(argv, credentialsArg, manifest.CredentialsMount)
	}
	devices[manifest.CredentialsVolume] = fixedCredentialDevice(pool)
	return argv, devices, nil
}

// restoreLegacyCredentials returns a migrated reconciler in the legacy form
// that its declaration gives: the legacy credential paths and one mount per
// legacy volume. Role hashes of earlier releases identify the role in that
// form. A role that never moved, or a set without the legacy declaration, is
// unchanged.
func restoreLegacyCredentials(mode string, argv []string, devices api.DevicesMap, set manifest.Set) ([]string, api.DevicesMap, error) {
	fixed, moved := devices[manifest.CredentialsVolume]
	if mode != "reconcile" || !moved || set.IncusOps.Spec.Credentials == nil {
		return argv, devices, nil
	}
	pool := fixed["pool"]
	if !maps.Equal(fixed, fixedCredentialDevice(pool)) {
		return nil, nil, errUpgrade
	}
	paths, credentialVolumes, err := legacyCredentials(set)
	if err != nil {
		return nil, nil, err
	}
	// The legacy reconciler also mounted the broker providers' token volumes.
	mounted := make(map[string]bool)
	for _, volume := range append(slices.Clone(credentialVolumes), set.ProviderCredentialVolumes()...) {
		mounted[volume] = true
	}
	volumes := slices.Sorted(maps.Keys(mounted))
	argv = slices.Clone(argv)
	for _, credential := range fixedCredentials {
		want, declared := paths[credential.flag]
		i, ok := flagIndex(argv, credential.flag)
		switch {
		case !ok && !declared && credential.flag == gitTokenFlag:
			continue
		case !ok || !declared || argv[i+1] != manifest.CredentialPath(credential.file):
			return nil, nil, errUpgrade
		}
		argv[i+1] = want
	}
	devices = cloneDevices(devices)
	delete(devices, manifest.CredentialsVolume)
	for _, volume := range volumes {
		if device, taken := devices[volume]; taken && !maps.Equal(device, credentialDevice(pool, volume)) {
			return nil, nil, errUpgrade
		}
		devices[volume] = credentialDevice(pool, volume)
	}
	return argv, devices, nil
}

// migratedRoleMatches proves before fencing that the migrated role hashes as
// the staged plan does. The hash of a migrated role is taken over the
// declaration of the target revision; a changed credential reference cannot
// be reversed to the staged form, so the migration is refused while the roles
// are still untouched.
func migratedRoleMatches(live *api.Instance, p Plan, r role, argv []string, devices api.DevicesMap) error {
	probe := *live
	probe.Config = maps.Clone(live.Config)
	probe.Config["oci.entrypoint"] = shellquote.Join(argv...)
	probe.Devices = devices
	hash, err := roleHash(&probe, p, r.mode)
	if err != nil || hash != r.hash {
		return fmt.Errorf("%w: role %s would not hash as staged after the credential migration", errUpgrade, r.name)
	}
	return nil
}

// credentialsMigrated verifies the migration on a live role: the migration
// changes nothing further.
func credentialsMigrated(live *api.Instance, mode string, set manifest.Set) bool {
	argv, err := roleArgs(live, mode)
	if err != nil {
		return false
	}
	wantArgv, wantDevices, err := migrateCredentials(mode, argv, live.Devices, set)
	return err == nil && slices.Equal(argv, wantArgv) && maps.EqualFunc(live.Devices, wantDevices, maps.Equal)
}

// snapshotSet decodes the desired snapshot of a plan.
func snapshotSet(p Plan) (manifest.Set, error) {
	set, err := manifest.DecodeSnapshot(p.Snapshot)
	if err != nil {
		return manifest.Set{}, errUpgrade
	}
	return set, nil
}

// stageCredentials copies the credential files into the fixed layout while
// the old reconciler still runs. The source of each file is the path that the
// live reconciler names for it, and the token of each Doppler provider is the
// file its tokenRef selects. A broker provider's token and the Incus
// credentials are required. The volume keeps the owner and identity of the
// deployment, and a file that exists with other content is refused. A retry
// after a partial copy is idempotent, and nothing the running roles read
// changes.
func stageCredentials(ctx context.Context, w native, p Plan, set manifest.Set, live *api.Instance) error {
	if _, moved := live.Devices[manifest.CredentialsVolume]; moved {
		return nil
	}
	pool := rolePool(live.Devices)
	if pool == "" {
		return errUpgrade
	}
	uid, gid, err := roleOwner(live)
	if err != nil {
		return err
	}
	argv, err := roleArgs(live, "reconcile")
	if err != nil {
		return err
	}
	var files []incusapi.CredentialFile
	defer func() {
		for _, file := range files {
			clear(file.Data)
		}
	}()
	read := func(volume, file string) ([]byte, error) {
		return w.ReadRetainedBootstrapFile(ctx, pool, volume, p.Owner, file, credentialFileLimit)
	}
	for _, credential := range fixedCredentials {
		i, ok := flagIndex(argv, credential.flag)
		if !ok {
			if credential.flag != gitTokenFlag {
				return errUpgrade
			}
			continue
		}
		volume, file, ok := splitCredentialPath(argv[i+1])
		if !ok {
			return errUpgrade
		}
		data, err := read(volume, file)
		if err != nil {
			return fmt.Errorf("%w: credential %s: %v", errUpgrade, credential.file, err)
		}
		files = append(files, incusapi.CredentialFile{Name: credential.file, Data: data})
	}
	for _, provider := range set.Providers {
		doppler := provider.Spec.Doppler
		if provider.Metadata.Project != set.IncusOps.Metadata.Project || doppler == nil || doppler.TokenRef == nil {
			continue
		}
		name := provider.Metadata.Name
		volume, file, err := legacyFile(set, *doppler.TokenRef)
		if err != nil {
			return err
		}
		data, err := read(volume, file)
		if err != nil {
			// Only the broker's providers are required: the old reconciler
			// mounted their tokens. Another provider whose token is absent
			// reports its own state; any other failure is retried.
			absent := api.StatusErrorCheck(err, http.StatusNotFound) || errors.Is(err, incusapi.ErrBootstrapResource)
			if slices.Contains(set.IncusOps.Spec.BrokerProviders, name) || !absent {
				return fmt.Errorf("%w: token of provider %s: %v", errUpgrade, name, err)
			}
			continue
		}
		files = append(files, incusapi.CredentialFile{Name: manifest.ProviderTokenFile(name), Data: data})
	}
	if err := w.PublishCredentials(ctx, pool, p.Owner, p.To, uid, gid, files); err != nil {
		return fmt.Errorf("%w: credentials layout: %v", errUpgrade, err)
	}
	return nil
}

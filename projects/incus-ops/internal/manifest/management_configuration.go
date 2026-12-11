package manifest

import (
	"errors"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// ManagementConfigurationKind declares the credentials of the management
// roles (ADR-040): the protected credential volumes and one named slot per
// role input.
const ManagementConfigurationKind Kind = "ManagementConfiguration"

type ManagementConfiguration = Object[ManagementConfigurationSpec]

type ManagementConfigurationSpec struct {
	Volumes   map[string]ManagementVolume   `json:"volumes"`
	Incus     ManagementIncus               `json:"incus"`
	Git       *ManagementGit                `json:"git,omitempty"`
	Providers map[string]ManagementProvider `json:"providers,omitempty"`
}

// ManagementVolume is the directory and owner of the credential files on one
// protected volume. The reconciler mounts it read-only at
// /ops-credentials/<volume>.
type ManagementVolume struct {
	Directory string `json:"directory"`
	UID       uint32 `json:"uid,omitempty"`
	GID       uint32 `json:"gid,omitempty"`
}

type ManagementIncus struct {
	ClientCertificate ManagementValue `json:"clientCertificate"`
	ClientKey         ManagementValue `json:"clientKey"`
}

type ManagementGit struct {
	Token ManagementValue `json:"token"`
}

type ManagementProvider struct {
	Token ManagementValue `json:"token"`
}

// ManagementValue uses the source grammar of Configuration. A management
// slot reads only a file on a protected volume: no literal value, Git path,
// provider or certificate, so the root of trust has no circular source.
type ManagementValue struct {
	ValueFrom *ManagementValueFrom `json:"valueFrom"`
}

type ManagementValueFrom struct {
	VolumeRef *VolumeFileRef `json:"volumeRef"`
}

// VolumeFileRef selects one file in a declared management volume.
type VolumeFileRef struct {
	Volume string `json:"volume"`
	Key    string `json:"key"`
}

const maxManagementVolumes = 16

func (spec *ManagementConfigurationSpec) normalize() error {
	if len(spec.Volumes) == 0 || len(spec.Volumes) > maxManagementVolumes || len(spec.Providers) > 64 {
		return errors.New("ManagementConfiguration requires between one and 16 credential volumes")
	}
	for name, volume := range spec.Volumes {
		if !validName(name) || !ManagementName(name) || strings.HasPrefix(name, IncusMetricsVolumePrefix) ||
			!validCredentialDirectory(volume.Directory) {
			return errors.New("invalid ManagementConfiguration credential volume")
		}
	}
	files := make(map[VolumeFileRef]bool)
	for _, value := range spec.slots() {
		ref, ok := value.ref()
		if !ok {
			return errors.New("a ManagementConfiguration slot requires exactly valueFrom.volumeRef")
		}
		if _, declared := spec.Volumes[ref.Volume]; !declared || !policy.ValidFileKey(ref.Key) || files[ref] {
			return errors.New("a ManagementConfiguration slot must select a distinct file of a declared volume")
		}
		files[ref] = true
	}
	for name := range spec.Volumes {
		used := false
		for file := range files {
			used = used || file.Volume == name
		}
		if !used {
			return errors.New("every ManagementConfiguration volume must hold a slot")
		}
	}
	for name := range spec.Providers {
		if !validName(name) || ManagementName(name) {
			return errors.New("invalid ManagementConfiguration provider name")
		}
	}
	return nil
}

func validCredentialDirectory(directory string) bool {
	if directory == "" || directory != path.Clean(directory) || path.IsAbs(directory) {
		return false
	}
	for _, part := range strings.Split(directory, "/") {
		if !validName(part) {
			return false
		}
	}
	return true
}

func (value ManagementValue) ref() (VolumeFileRef, bool) {
	if value.ValueFrom == nil || value.ValueFrom.VolumeRef == nil {
		return VolumeFileRef{}, false
	}
	return *value.ValueFrom.VolumeRef, true
}

func (spec ManagementConfigurationSpec) slots() []ManagementValue {
	values := []ManagementValue{spec.Incus.ClientCertificate, spec.Incus.ClientKey}
	if spec.Git != nil {
		values = append(values, spec.Git.Token)
	}
	for _, name := range slices.Sorted(maps.Keys(spec.Providers)) {
		values = append(values, spec.Providers[name].Token)
	}
	return values
}

// ManagementFile is one compiled management credential: a file on a
// credential volume.
type ManagementFile struct {
	Source LocalFileSpec
	Key    string
}

// ManagementCredentialFiles is the compiled management input that bootstrap,
// admission, the provider credential volumes and the material authority read.
// Git revisions declare it with a ManagementConfiguration. Journal snapshots
// and handoff plans written by releases before ADR-040 use the removed
// IncusOps.spec.credentials with localFile providers and Doppler tokenRefs;
// they compile to the same model, so this release can execute the handoff a
// previous release staged and keep that revision active until Git provides
// a ManagementConfiguration.
type ManagementCredentialFiles struct {
	ClientCertificate ManagementFile
	ClientKey         ManagementFile
	GitToken          *ManagementFile
	// ProviderTokens holds the token of each Doppler provider, keyed by the
	// provider's project and name.
	ProviderTokens map[MetadataKey]ManagementFile
	// Volumes are the protected management volumes of a
	// ManagementConfiguration. Nothing on them is available to a workload.
	Volumes []LocalFileSpec
}

var errManagementCredentials = errors.New("management credentials must select direct same-project localFile keys")

// ManagementCredentialFiles compiles the management input of a set.
func (set Set) ManagementCredentialFiles() (ManagementCredentialFiles, error) {
	switch {
	case set.ManagementConfiguration != nil:
		return set.compileManagementConfiguration()
	case set.IncusOps != nil:
		return set.compileLegacyManagementCredentials()
	default:
		return ManagementCredentialFiles{}, errors.New("management credentials require a ManagementConfiguration")
	}
}

func (set Set) compileManagementConfiguration() (ManagementCredentialFiles, error) {
	config := set.ManagementConfiguration
	project := config.Metadata.Project
	if set.IncusOps != nil {
		if set.IncusOps.Metadata.Project != project {
			return ManagementCredentialFiles{}, errors.New("ManagementConfiguration must be in the project of IncusOps")
		}
		if set.IncusOps.Spec.Credentials != nil {
			return ManagementCredentialFiles{}, errors.New("IncusOps.spec.credentials cannot be combined with a ManagementConfiguration")
		}
	}
	file := func(value ManagementValue) ManagementFile {
		ref, _ := value.ref()
		volume := config.Spec.Volumes[ref.Volume]
		return ManagementFile{Source: LocalFileSpec{Volume: ref.Volume, Directory: volume.Directory,
			UID: volume.UID, GID: volume.GID}, Key: ref.Key}
	}
	result := ManagementCredentialFiles{
		ClientCertificate: file(config.Spec.Incus.ClientCertificate),
		ClientKey:         file(config.Spec.Incus.ClientKey),
		ProviderTokens:    make(map[MetadataKey]ManagementFile),
	}
	if config.Spec.Git != nil {
		token := file(config.Spec.Git.Token)
		result.GitToken = &token
	}
	for _, name := range slices.Sorted(maps.Keys(config.Spec.Volumes)) {
		volume := config.Spec.Volumes[name]
		result.Volumes = append(result.Volumes, LocalFileSpec{Volume: name, Directory: volume.Directory,
			UID: volume.UID, GID: volume.GID})
	}
	for _, provider := range set.Providers {
		key := MetadataKey{provider.Metadata.Project, provider.Metadata.Name}
		if provider.Spec.Doppler != nil && provider.Spec.Doppler.TokenRef != nil {
			return ManagementCredentialFiles{}, errors.New("a Doppler tokenRef cannot be combined with a ManagementConfiguration")
		}
		slot, hasSlot := config.Spec.Providers[key.Name]
		isDoppler := provider.Spec.Doppler != nil
		if key.Project != project {
			if isDoppler {
				return ManagementCredentialFiles{}, errors.New("a Doppler provider needs a token slot in the ManagementConfiguration of its project")
			}
			continue
		}
		if isDoppler != hasSlot {
			return ManagementCredentialFiles{}, errors.New("every Doppler provider needs exactly one ManagementConfiguration token slot")
		}
		if hasSlot {
			result.ProviderTokens[key] = file(slot.Token)
		}
		if local := provider.Spec.LocalFile; local != nil {
			if _, managed := config.Spec.Volumes[local.Volume]; managed {
				return ManagementCredentialFiles{}, errors.New("a localFile provider cannot read a management credential volume")
			}
		}
	}
	for name := range config.Spec.Providers {
		if _, ok := result.ProviderTokens[MetadataKey{project, name}]; !ok {
			return ManagementCredentialFiles{}, errors.New("a ManagementConfiguration token slot must name a declared Doppler provider")
		}
	}
	return result, nil
}

// compileLegacyManagementCredentials compiles the removed form, which only
// journal snapshots of earlier releases contain. It keeps their rules and is
// removed after one release window (#486).
func (set Set) compileLegacyManagementCredentials() (ManagementCredentialFiles, error) {
	project := set.IncusOps.Metadata.Project
	credentials := set.IncusOps.Spec.Credentials
	if credentials == nil {
		return ManagementCredentialFiles{}, errors.New("management requires a ManagementConfiguration or IncusOps.spec.credentials")
	}
	local := func(project string, ref DirectSecretRef) (ManagementFile, bool) {
		if !ref.validDirect() {
			return ManagementFile{}, false
		}
		for _, provider := range set.Providers {
			if provider.Metadata.Project == project && provider.Metadata.Name == ref.Provider && provider.Spec.LocalFile != nil {
				return ManagementFile{Source: *provider.Spec.LocalFile, Key: ref.Key}, true
			}
		}
		return ManagementFile{}, false
	}
	var result ManagementCredentialFiles
	var ok, keyOK bool
	result.ClientCertificate, ok = local(project, credentials.IncusClientCertificate)
	result.ClientKey, keyOK = local(project, credentials.IncusClientKey)
	if !ok || !keyOK {
		return ManagementCredentialFiles{}, errManagementCredentials
	}
	if credentials.GitToken != nil {
		token, ok := local(project, *credentials.GitToken)
		if !ok {
			return ManagementCredentialFiles{}, errManagementCredentials
		}
		result.GitToken = &token
	}
	result.ProviderTokens = make(map[MetadataKey]ManagementFile)
	for _, provider := range set.Providers {
		doppler := provider.Spec.Doppler
		if doppler == nil {
			continue
		}
		if doppler.TokenRef == nil {
			return ManagementCredentialFiles{}, errors.New("a Doppler provider needs a tokenRef or a ManagementConfiguration")
		}
		token, ok := local(provider.Metadata.Project, *doppler.TokenRef)
		if !ok {
			return ManagementCredentialFiles{}, errors.New("the Doppler tokenRef must select a direct same-project localFile key")
		}
		result.ProviderTokens[MetadataKey{provider.Metadata.Project, provider.Metadata.Name}] = token
	}
	return result, nil
}

// dopplerToken returns the token file of a Doppler provider. Journal
// snapshots of earlier releases without an IncusOps resource select it with
// the removed tokenRef.
func (set Set) dopplerToken(key MetadataKey, providers map[MetadataKey]SecretProviderSpec) (ManagementFile, bool) {
	spec, ok := providers[key]
	if !ok || spec.Doppler == nil {
		return ManagementFile{}, false
	}
	if set.ManagementConfiguration != nil || set.IncusOps != nil {
		files, err := set.ManagementCredentialFiles()
		if err != nil {
			return ManagementFile{}, false
		}
		token, ok := files.ProviderTokens[key]
		return token, ok
	}
	if spec.Doppler.TokenRef == nil {
		return ManagementFile{}, false
	}
	token, ok := providers[MetadataKey{key.Project, spec.Doppler.TokenRef.Provider}]
	if !ok || token.LocalFile == nil {
		return ManagementFile{}, false
	}
	return ManagementFile{Source: *token.LocalFile, Key: spec.Doppler.TokenRef.Key}, true
}

// rejectRemovedCredentials enforces ADR-040 for Git revisions: the removed
// credential fields are rejected, and a deployment declares its management
// credentials with a ManagementConfiguration.
func (set Set) rejectRemovedCredentials() error {
	if set.IncusOps != nil && set.IncusOps.Spec.Credentials != nil {
		return errors.New("IncusOps.spec.credentials was removed: declare the management credentials in a ManagementConfiguration (ADR-040)")
	}
	for _, provider := range set.Providers {
		if provider.Spec.Doppler != nil && provider.Spec.Doppler.TokenRef != nil {
			return errors.New("SecretProvider.spec.doppler.tokenRef was removed: declare the token in a ManagementConfiguration providers slot (ADR-040)")
		}
	}
	if set.IncusOps != nil && set.ManagementConfiguration == nil {
		return errors.New("IncusOps requires a ManagementConfiguration (ADR-040)")
	}
	return nil
}

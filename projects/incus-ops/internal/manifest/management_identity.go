package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Management identity schemes. Scheme 1 hashes the decoded management
// configuration after release defaults; releases up to v0.30 staged handoffs
// with it. Scheme 2 hashes the authored management input plus the target
// image, so release-derived defaults cannot change it (#453). A release
// accepts identities of its current scheme and of the one scheme before it.
const (
	ManagementIdentityScheme         = 2
	PreviousManagementIdentityScheme = 1
)

// ManagementIdentity returns the identity of the current scheme. It binds the
// authored role definitions, their networks and credential declarations, and
// the target image. Workload-only revisions keep this identity.
func (set Set) ManagementIdentity() (string, error) {
	return set.ManagementIdentityOf(ManagementIdentityScheme)
}

// ManagementIdentityOf computes the identity under an accepted scheme.
func (set Set) ManagementIdentityOf(scheme int) (string, error) {
	switch scheme {
	case ManagementIdentityScheme:
		if set.management == nil {
			if _, err := set.managementInstances(); err != nil {
				return "", err
			}
			return "", errors.New("the authored management input is unavailable")
		}
		data, err := json.Marshal(set.management)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:]), nil
	case PreviousManagementIdentityScheme:
		return set.decodedManagementIdentity()
	default:
		return "", fmt.Errorf("management identity scheme %d is not supported", scheme)
	}
}

// MatchManagementIdentity reports the accepted scheme under which this set
// reproduces identity. An installation keeps an identity of the previous
// scheme until its next management handoff.
func (set Set) MatchManagementIdentity(identity string) (int, bool) {
	for _, scheme := range []int{ManagementIdentityScheme, PreviousManagementIdentityScheme} {
		if id, err := set.ManagementIdentityOf(scheme); err == nil && id == identity {
			return scheme, true
		}
	}
	return 0, false
}

// decodedManagementIdentity is identity scheme 1. ManagementTransition also
// uses it to compare two sets decoded by the same release.
func (set Set) decodedManagementIdentity() (string, error) {
	return set.decodedManagementHash(false)
}

// decodedManagementHash hashes the decoded management configuration. With
// compiled set, the credential declarations are replaced by the files they
// compile to, so the deprecated credential form and a ManagementConfiguration
// naming the same files hash alike (ADR-040). Identity scheme 1 uses the
// declarations themselves.
func (set Set) decodedManagementHash(compiled bool) (string, error) {
	roles, err := set.managementInstances()
	if err != nil {
		return "", err
	}
	config := struct {
		Metadata  Metadata
		Spec      IncusOpsSpec
		Roles     map[string]InstanceSpec
		Providers map[string]SecretProviderSpec
		Networks  map[string]NetworkSpec `json:",omitempty"`
		// Management is absent for the deprecated credential form, which
		// keeps the scheme-1 identity of earlier releases.
		Management *ManagementConfigurationSpec `json:",omitempty"`
		Compiled   *compiledManagementFiles     `json:",omitempty"`
	}{
		Metadata:  identityMetadata(set.IncusOps.Metadata),
		Spec:      set.IncusOps.Spec,
		Roles:     make(map[string]InstanceSpec),
		Providers: make(map[string]SecretProviderSpec),
	}
	// The status reader is a workload-only attachment. It does not change
	// either bootstrap management role's configuration or credentials.
	config.Spec.StatusConsumer = nil
	config.Spec.Prune = nil
	config.Spec.ScrapeConsumers = nil
	// The reconciler applies its control API trust from the accepted
	// revision; changing it does not change either role.
	config.Spec.ControlAPI = nil
	for _, role := range []Instance{roles.Reconciler, roles.Broker} {
		config.Roles[role.Metadata.Name] = identitySpec(role.Spec)
	}
	for _, network := range set.managementNetworks(roles) {
		if config.Networks == nil {
			config.Networks = make(map[string]NetworkSpec)
		}
		config.Networks[network.Metadata.Name] = network.Spec
	}
	// A set whose declarations do not compile hashes them as written.
	files, err := set.ManagementCredentialFiles()
	if compiled && err == nil {
		config.Compiled = &compiledManagementFiles{ClientCertificate: files.ClientCertificate,
			ClientKey: files.ClientKey, GitToken: files.GitToken, ProviderTokens: make(map[string]ManagementFile)}
		for key, token := range files.ProviderTokens {
			config.Compiled.ProviderTokens[key.Project+"/"+key.Name] = token
		}
		config.Spec.Credentials = nil
		for _, alias := range set.IncusOps.Spec.BrokerProviders {
			for _, provider := range set.Providers {
				if provider.Metadata.Project != set.IncusOps.Metadata.Project || provider.Metadata.Name != alias {
					continue
				}
				spec := provider.Spec
				if spec.Doppler != nil {
					doppler := *spec.Doppler
					doppler.TokenRef = nil
					spec.Doppler = &doppler
				}
				config.Providers[alias] = spec
			}
		}
	} else {
		for _, provider := range set.managementProviders() {
			config.Providers[provider.Metadata.Name] = provider.Spec
		}
		if set.ManagementConfiguration != nil {
			config.Management = &set.ManagementConfiguration.Spec
		}
	}
	data, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// compiledManagementFiles is the hashed form of ManagementCredentialFiles.
// Management volumes are left out: they follow from the files.
type compiledManagementFiles struct {
	ClientCertificate ManagementFile
	ClientKey         ManagementFile
	GitToken          *ManagementFile `json:",omitempty"`
	ProviderTokens    map[string]ManagementFile
}

// managementProviders selects the secret providers that the management roles
// read at bootstrap, including the token provider of a Doppler provider.
func (set Set) managementProviders() []SecretProvider {
	project := set.IncusOps.Metadata.Project
	selected := make(map[string]SecretProvider)
	include := func(name string) {
		for _, provider := range set.Providers {
			if provider.Metadata.Project != project || provider.Metadata.Name != name {
				continue
			}
			selected[name] = provider
			if provider.Spec.Doppler != nil && provider.Spec.Doppler.TokenRef != nil {
				token := provider.Spec.Doppler.TokenRef.Provider
				for _, tp := range set.Providers {
					if tp.Metadata.Project == project && tp.Metadata.Name == token {
						selected[token] = tp
					}
				}
			}
		}
	}
	spec := set.IncusOps.Spec
	for _, alias := range spec.BrokerProviders {
		include(alias)
	}
	if credentials := spec.Credentials; credentials != nil {
		include(credentials.IncusClientCertificate.Provider)
		include(credentials.IncusClientKey.Provider)
		if credentials.GitToken != nil {
			include(credentials.GitToken.Provider)
		}
	}
	providers := make([]SecretProvider, 0, len(selected))
	for _, name := range slices.Sorted(maps.Keys(selected)) {
		providers = append(providers, selected[name])
	}
	return providers
}

// RoleSettings are the native settings of one management role that a
// handoff can change on the stopped role without a new bootstrap.
type RoleSettings struct {
	Network string            `json:",omitempty"`
	Config  map[string]string `json:",omitempty"`
}

// Equal reports whether both settings select the same network and config.
func (s RoleSettings) Equal(other RoleSettings) bool {
	return s.Network == other.Network && maps.Equal(s.Config, other.Config)
}

// ManagementTransition describes an accepted change of the management roles.
// From and To hold the settings of each role, keyed by role name.
type ManagementTransition struct {
	Image        ImageSpec
	ImageChanged bool
	From         map[string]RoleSettings
	To           map[string]RoleSettings
	// CredentialsMigrated reports a changed credential declaration that
	// compiles to the same files, such as the move to a
	// ManagementConfiguration. The roles keep their layout.
	CredentialsMigrated bool
}

// HandoffConfigKey reports whether a management handoff may change the role
// configuration key. Other keys remain bootstrap inputs.
func HandoffConfigKey(key string) bool {
	return strings.HasPrefix(key, "boot.") || strings.HasPrefix(key, "limits.")
}

// ManagementUpgrade recognizes a change to the single public OCI image shared
// by both management roles. All other bootstrap inputs must remain equivalent.
func (set Set) ManagementUpgrade(previous Set) (ImageSpec, error) {
	transition, err := set.ManagementTransition(previous)
	if err != nil {
		return ImageSpec{}, err
	}
	for name, to := range transition.To {
		if !transition.ImageChanged || !to.Equal(transition.From[name]) {
			return ImageSpec{}, errors.New("management upgrade requires a digest change on the shared image")
		}
	}
	return transition.Image, nil
}

// ManagementTransition recognizes a coordinated management handoff. It
// accepts a digest change of the shared image, a change of the role network
// and of handoff configuration keys, or both. All other bootstrap inputs
// must remain equivalent, including the networks' own specifications.
func (set Set) ManagementTransition(previous Set) (ManagementTransition, error) {
	none := errors.New("management handoff requires a digest change on the shared image or a supported role settings change")
	before, err := previous.managementImage()
	if err != nil {
		return ManagementTransition{}, err
	}
	after, err := set.managementImage()
	if err != nil {
		return ManagementTransition{}, err
	}
	old, err := previous.managementInstances()
	if err != nil {
		return ManagementTransition{}, err
	}
	prior := map[string]Instance{old.Reconciler.Metadata.Name: old.Reconciler, old.Broker.Metadata.Name: old.Broker}
	t := ManagementTransition{Image: after, ImageChanged: before.Source.OCI.Digest != after.Source.OCI.Digest,
		From: make(map[string]RoleSettings), To: make(map[string]RoleSettings)}
	changed := t.ImageChanged

	normalized := set
	normalized.Instances = append([]Instance(nil), set.Instances...)
	for i := range normalized.Instances {
		instance := &normalized.Instances[i]
		name := instance.Metadata.Name
		if instance.Metadata.Project != set.IncusOps.Metadata.Project ||
			(name != set.IncusOps.Spec.ReconcilerRef.Name && name != set.IncusOps.Spec.BrokerRef.Name) {
			continue
		}
		was, ok := prior[name]
		if !ok || (was.Spec.NetworkRef == nil) != (instance.Spec.NetworkRef == nil) {
			return ManagementTransition{}, none
		}
		source := *instance.Spec.Source.OCI
		source.Digest = before.Source.OCI.Digest
		instance.Spec.Source = &ImageSourceSpec{OCI: &source}
		if instance.Spec.NetworkRef != nil {
			ref := *instance.Spec.NetworkRef
			ref.Name = was.Spec.NetworkRef.Name
			instance.Spec.NetworkRef = &ref
		}
		instance.Spec.Incus.Config = handoffConfig(instance.Spec.Incus.Config, was.Spec.Incus.Config)
		from, to := roleSettings(was.Spec), roleSettings(set.Instances[i].Spec)
		t.From[name], t.To[name] = from, to
		changed = changed || !from.Equal(to)
	}
	if len(t.To) != 2 {
		return ManagementTransition{}, none
	}
	// Both sets were decoded by this release, so the decoded identity
	// compares every other bootstrap input including derived values. The
	// credential declarations may change form as long as they compile to the
	// same files; the role layout then stays the same (ADR-040).
	oldFiles, err := previous.decodedManagementHash(true)
	if err != nil {
		return ManagementTransition{}, err
	}
	sameFiles, err := normalized.decodedManagementHash(true)
	if err != nil || sameFiles != oldFiles {
		return ManagementTransition{}, none
	}
	oldIdentity, err := previous.decodedManagementIdentity()
	if err != nil {
		return ManagementTransition{}, err
	}
	sameIdentity, err := normalized.decodedManagementIdentity()
	if err != nil {
		return ManagementTransition{}, err
	}
	t.CredentialsMigrated = sameIdentity != oldIdentity
	if !changed && !t.CredentialsMigrated {
		return ManagementTransition{}, none
	}
	return t, nil
}

func roleSettings(spec InstanceSpec) RoleSettings {
	var settings RoleSettings
	if spec.NetworkRef != nil {
		settings.Network = spec.NetworkRef.Name
	}
	if spec.Incus.Config != nil {
		for key, value := range *spec.Incus.Config {
			if HandoffConfigKey(key) {
				if settings.Config == nil {
					settings.Config = make(map[string]string)
				}
				settings.Config[key] = value
			}
		}
	}
	return settings
}

// handoffConfig keeps the desired non-handoff keys and the previous handoff
// keys, so that the identity comparison covers every other configuration key.
func handoffConfig(desired, previous *map[string]string) *map[string]string {
	result := make(map[string]string)
	if desired != nil {
		for key, value := range *desired {
			if !HandoffConfigKey(key) {
				result[key] = value
			}
		}
	}
	if previous != nil {
		for key, value := range *previous {
			if HandoffConfigKey(key) {
				result[key] = value
			}
		}
	}
	if len(result) == 0 && previous == nil {
		return nil
	}
	return &result
}

func (set Set) managementImage() (ImageSpec, error) {
	roles, err := set.managementInstances()
	if err != nil {
		return ImageSpec{}, err
	}
	reconciler, ok := roles.Reconciler.Spec.ImportImage()
	broker, brokerOK := roles.Broker.Spec.ImportImage()
	if ok && brokerOK && reconciler.Source.OCI != nil && broker.Source.OCI != nil &&
		reconciler.Source.OCI.PullAuth == nil && broker.Source.OCI.PullAuth == nil &&
		reconciler.Architecture == broker.Architecture && *reconciler.Source.OCI == *broker.Source.OCI &&
		reconciler.Source.OCI.Digest != "sha256:"+strings.Repeat("0", 64) {
		return reconciler, nil
	}
	return ImageSpec{}, errors.New("management roles must use the same published public OCI image")
}

// identitySpec keeps the identity stable across releases. ADR-037 derives
// boot.autorestart (and owns the autostart priority and delay) for management
// roles; a release that adds a derived key must not change the identity a
// previous release computed for the same manifests, or the handoff worker
// rejects the staged plan.
func identitySpec(spec InstanceSpec) InstanceSpec {
	if spec.Incus.Config == nil {
		return spec
	}
	cfg := maps.Clone(*spec.Incus.Config)
	for _, key := range []string{"boot.autorestart", "boot.autostart.priority", "boot.autostart.delay"} {
		delete(cfg, key)
	}
	spec.Incus.Config = &cfg
	return spec
}

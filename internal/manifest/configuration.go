package manifest

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const MaxFileBytes = 256 << 10

func validFileContent(content string) bool {
	return len(content) <= MaxFileBytes && utf8.ValidString(content) && !strings.ContainsRune(content, 0)
}

func (out *SecretOutput) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &out.Key)
	}
	type object SecretOutput
	return decodeStrict(data, (*object)(out))
}

func (spec *SecretSpec) normalize() error {
	spec.Type = defaultString(spec.Type, "Workload")
	if !validName(spec.Provider) || len(spec.Keys) == 0 || len(spec.Keys) > 64 || len(spec.Extract) > 64 {
		return errors.New("invalid secret provider or key map")
	}
	if spec.Type != "DNSAuth" && len(spec.InstanceRefs) != 0 {
		return errors.New("instanceRefs is available only on DNSAuth secrets")
	}
	switch spec.Type {
	case "Workload":
		if spec.Scope != nil {
			return errors.New("workload secrets cannot declare registry scope")
		}
	case "DNSAuth":
		if spec.Scope != nil || len(spec.Keys) != 1 {
			return errors.New("DNSAuth requires one credential output")
		}
		seen := make(map[string]bool, len(spec.InstanceRefs))
		for _, ref := range spec.InstanceRefs {
			if !validName(ref.Name) || ManagementName(ref.Name) || seen[ref.Name] {
				return errors.New("DNSAuth has an invalid or duplicate instance reference")
			}
			seen[ref.Name] = true
		}
	case "RegistryAuth":
		if !spec.validRegistryScope() {
			return errors.New("RegistryAuth requires scoped username and password outputs")
		}
	default:
		return errors.New("invalid Secret type")
	}
	for name, input := range spec.Extract {
		if !validName(name) || !validName(input.Key) {
			return errors.New("invalid Secret extraction")
		}
	}
	for name, output := range spec.Keys {
		if !validName(name) || (output.Key == "") == (output.Template == "") ||
			(output.Key != "" && !validName(output.Key)) ||
			(output.Template != "" && (len(spec.Extract) == 0 || !validFileContent(output.Template))) {
			return errors.New("invalid secret key mapping")
		}
	}
	return nil
}

func (spec *SecretSpec) validRegistryScope() bool {
	if spec.Scope == nil || len(spec.Keys) != 2 || spec.Keys["username"] == (SecretOutput{}) ||
		spec.Keys["password"] == (SecretOutput{}) || len(spec.Scope.Repositories) == 0 {
		return false
	}
	origin, valid := registryOrigin(spec.Scope.Registry)
	if !valid {
		return false
	}
	spec.Scope.Registry = origin
	seen := make(map[string]bool)
	for _, repository := range spec.Scope.Repositories {
		if !validRepository(repository) || seen[repository] {
			return false
		}
		seen[repository] = true
	}
	return true
}

func (spec *StoragePoolSpec) normalize() error {
	spec.DeletionPolicy = defaultString(spec.DeletionPolicy, "Retain")
	if spec.DeletionPolicy != "Retain" || spec.Incus.Driver != "dir" {
		return errors.New("unsupported pool lifecycle or driver")
	}
	return nil
}

// InstanceGrants resolves references against the same snapshot. Broker
// authorization still belongs exclusively to the consuming instance.
func (set Set) InstanceGrants() (map[Identity]SecretBinding, error) {
	providers, protected, err := set.providerReferences()
	if err != nil {
		return nil, err
	}
	secrets := make(map[MetadataKey]SecretSpec, len(set.Secrets))
	files := make(map[MetadataKey]bool, len(set.Files))
	pools := make(map[string]bool, len(set.StoragePools))
	legacy := make(map[MetadataKey]bool, len(set.SecretBindings))
	instances := make(map[MetadataKey]bool, len(set.Instances))
	for _, item := range set.Instances {
		instances[MetadataKey{item.Metadata.Project, item.Metadata.Name}] = true
	}
	for _, item := range set.Secrets {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		for _, ref := range item.Spec.InstanceRefs {
			if !instances[MetadataKey{key.Project, ref.Name}] {
				return nil, errors.New("DNSAuth instance reference must select a same-project Instance")
			}
		}
		if _, exists := secrets[key]; exists || ManagementName(key.Name) {
			return nil, errors.New("duplicate or reserved Secret identity")
		}
		secrets[key] = item.Spec
	}
	for _, item := range set.Files {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		if files[key] || ManagementName(key.Name) {
			return nil, errors.New("duplicate or reserved File identity")
		}
		files[key] = true
	}
	for _, item := range set.StoragePools {
		if pools[item.Metadata.Name] || ManagementName(item.Metadata.Name) {
			return nil, errors.New("duplicate or reserved StoragePool name")
		}
		pools[item.Metadata.Name] = true
	}
	for _, item := range set.SecretBindings {
		key := MetadataKey{defaultString(item.Spec.InstanceRef.Project, item.Metadata.Project), item.Spec.InstanceRef.Name}
		legacy[key] = true
	}

	grants := make(map[Identity]SecretBinding)
	var brokerProviders []string
	if set.IncusOps != nil {
		brokerProviders = set.IncusOps.Spec.BrokerProviders
	}
	for _, item := range set.Instances {
		key := MetadataKey{item.Metadata.Project, item.Metadata.Name}
		grant, err := resolveInstanceGrant(item, files, secrets, providers, protected, brokerProviders)
		if err != nil {
			return nil, err
		}
		if len(grant.Env)+len(grant.Files) == 0 {
			if item.Spec.SecretRefresh != nil {
				return nil, errors.New("secret refresh requires selected Workload outputs")
			}
			continue
		}
		if legacy[key] {
			return nil, errors.New("instance combines a legacy SecretBinding with secret references")
		}
		id := Identity{Kind: InstanceKind, Project: key.Project, Name: key.Name}
		grants[id] = SecretBinding{APIVersion: Version, Kind: SecretBindingKind, Metadata: item.Metadata, Spec: grant}
	}
	return grants, nil
}

type MetadataKey struct{ Project, Name string }

func resolveInstanceGrant(item Instance, files map[MetadataKey]bool, secrets map[MetadataKey]SecretSpec,
	providers map[MetadataKey]SecretProviderSpec,
	protected map[providerKey]bool,
	brokerProviders []string,
) (SecretBindingSpec, error) {
	grant := SecretBindingSpec{
		InstanceRef: Reference{Kind: InstanceKind, Name: item.Metadata.Name, Project: item.Metadata.Project},
		Provider:    policy.Doppler,
	}
	if len(item.Spec.Files)+len(item.Spec.SecretEnv) == 0 {
		return grant, nil
	}
	if item.Spec.Incus.Type != api.InstanceTypeContainer || (item.Spec.Incus.Source != nil && item.Spec.Incus.Source.Protocol != "oci") {
		return grant, errors.New("file and secret references require an OCI container")
	}
	resolve := func(ref SecretReference, environment bool) (string, error) {
		secret, present := secrets[MetadataKey{item.Metadata.Project, ref.Name}]
		output, mapped := secret.Keys[ref.Key]
		authorized := defaultString(secret.Type, "Workload") == "Workload" ||
			(environment && secret.Type == "DNSAuth" && slices.Contains(secret.InstanceRefs, NamedReference{Name: item.Metadata.Name}))
		if !present || !mapped || !authorized {
			return "", errors.New("secret reference must select a declared entry in the same project")
		}
		if outputUsesProtected(MetadataKey{item.Metadata.Project, secret.Provider}, secret, output, protected) {
			return "", errors.New("workloads cannot select a protected management credential")
		}
		if len(brokerProviders) != 0 && !slices.Contains(brokerProviders, secret.Provider) {
			return "", errors.New("workload Secret provider must be listed by the IncusOps")
		}
		provider := providers[MetadataKey{item.Metadata.Project, secret.Provider}]
		if provider.Type == "" && output.Key != "" {
			if !policy.ValidSecretKey(output.Key) {
				return "", errors.New("invalid legacy provider key")
			}
			return output.Key, nil
		}
		projection := compileProjection(item.Metadata.Project, provider, secret, output, providers, secrets)
		if _, err := projection.Plan(); err != nil {
			return "", err
		}
		if grant.Outputs == nil {
			grant.Outputs = make(map[string]policy.Projection)
		}
		id := projection.Selector()
		grant.Outputs[id] = projection
		return id, nil
	}
	for _, name := range slices.Sorted(maps.Keys(item.Spec.SecretEnv)) {
		key, err := resolve(item.Spec.SecretEnv[name], true)
		if err != nil || !policy.ValidEnvName(name) {
			return grant, errors.New("invalid environment secret reference")
		}
		grant.Env = append(grant.Env, SecretRef{Name: name, Key: key})
	}

	var paths []string
	if item.Spec.Incus.Devices != nil {
		for _, device := range *item.Spec.Incus.Devices {
			target := device["path"]
			if target != "/" {
				paths = append(paths, target)
			}
		}
	}
	for _, target := range slices.Sorted(maps.Keys(item.Spec.Files)) {
		mount := item.Spec.Files[target]
		if !absoluteFilePath(target) || (mount.FileRef == "") == (mount.SecretRef == nil) {
			return grant, errors.New("file target requires exactly one valid reference")
		}
		for _, existing := range paths {
			if pathsOverlap(target, existing) {
				return grant, errors.New("file target conflicts with another mount")
			}
		}
		paths = append(paths, target)
		if mount.SecretRef != nil {
			key, err := resolve(*mount.SecretRef, false)
			if err != nil || !policy.ValidSecretFile(target) {
				return grant, errors.New("invalid secret file reference")
			}
			grant.Files = append(grant.Files, SecretFileRef{Path: target, Key: key})
			continue
		}
		if !files[MetadataKey{item.Metadata.Project, mount.FileRef}] || pathsOverlap(target, policy.SecretDirectory) ||
			pathsOverlap(target, "/ops-init") || pathsOverlap(target, "/ops-launch") || pathsOverlap(target, "/ops-socket") {
			return grant, errors.New("file reference must select a File in the same project and an unreserved target")
		}
	}
	return grant, nil
}

func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

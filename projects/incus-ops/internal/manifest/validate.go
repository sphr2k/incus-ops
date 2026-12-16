package manifest

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lxc/incus/v7/shared/api"
)

var (
	resourceName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]*[A-Za-z0-9])?$`)
	fingerprint  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func validName(name string) bool {
	return len(name) <= 255 && resourceName.MatchString(name)
}

// ValidName reports whether name is a valid resource name, such as a
// provider name, which is also a volume file name (ADR-044).
func ValidName(name string) bool {
	return validName(name)
}

// ManagementName identifies the namespace owned by external bootstrap.
func ManagementName(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), "ops-")
}

func (spec *InstanceSpec) normalizeInstancePolicy(version string) error {
	if version != LifecycleVersion && (spec.AutoStart != nil || spec.AutoRestart != nil) {
		return errors.New("autoStart and autoRestart require v1alpha3")
	}
	if version == Version {
		if spec.Health != nil {
			return errors.New("instance health requires v1alpha2")
		}
		return nil
	}
	if version == InstanceVersion {
		spec.PowerState = defaultString(spec.PowerState, "Running")
	}
	if spec.Health == nil {
		spec.Health = &InstanceHealth{Mode: "Instance"}
	}
	switch spec.Health.Mode {
	case "Instance", "Disabled":
		if spec.Health.Port != 0 {
			return errors.New("health port requires TCP mode")
		}
	case "TCP":
		address, err := netip.ParseAddr(spec.IPv4Address)
		if spec.Health.Port == 0 || err != nil || !address.Is4() || !address.IsPrivate() {
			return errors.New("TCP health requires a port and a private static IPv4 address on a managed network")
		}
	default:
		return errors.New("health mode must be Instance, TCP or Disabled")
	}
	return nil
}

func (spec *InstanceSpec) normalize(lifecyclePreview, management bool) error {
	for _, publication := range spec.DNS {
		if !ValidDNSName(publication.Hostname) || !validName(publication.ProviderRef.Name) {
			return errors.New("DNS requires a canonical fully qualified hostname and a provider reference")
		}
	}
	if err := spec.validateHostPorts(); err != nil {
		return err
	}
	if spec.NetworkRef != nil && spec.NetworkRef.Kind == "" {
		// The kind is optional; spelling it or not is the same reference, also
		// for the management identity.
		spec.NetworkRef.Kind = NetworkKind
	}
	if err := spec.validateNetworkAttachment(); err != nil {
		return err
	}
	if err := spec.normalizeMounts(); err != nil {
		return err
	}
	switch spec.Incus.Type {
	case api.InstanceTypeContainer, api.InstanceTypeVM:
	default:
		return errors.New("instance type must be container or virtual-machine")
	}
	source := spec.Incus.Source
	if spec.Source != nil {
		importImage, ok := spec.ImportImage()
		if !ok || source != nil {
			return errors.New("inline source requires incus.architecture and excludes incus.source")
		}
		if err := importImage.normalize(); err != nil {
			return err
		}
		if spec.Source.Disk != nil && spec.Incus.Type != api.InstanceTypeVM {
			return errors.New("a disk source requires a VM")
		}
	}
	oci := (source != nil && source.Protocol == "oci") || (spec.Source != nil && spec.Source.OCI != nil)
	if source != nil && !source.valid() {
		return errors.New("instance source must be a local image fingerprint or an HTTPS OCI image without credentials")
	}
	if oci && spec.Incus.Type != api.InstanceTypeContainer {
		return errors.New("OCI images require a container")
	}
	if err := spec.normalizePreStart(oci, management); err != nil {
		return err
	}
	spec.applyLifecycleDefaults(lifecyclePreview, management, oci)
	if lifecyclePreview && management && (spec.RootLifecycle != "Persistent" ||
		spec.UpdatePolicy != "Manual" || spec.DeletionPolicy != "Retain") {
		return errors.New("management roles require Persistent, Manual and Retain lifecycle")
	}
	if !slices.Contains([]string{"Running", "Stopped", "Unmanaged"}, spec.PowerState) {
		return errors.New("invalid instance powerState")
	}
	switch spec.RootLifecycle {
	case "Persistent":
	case "Disposable":
		if !oci {
			return errors.New("disposable root requires an explicit OCI image")
		}
		if lifecyclePreview && source != nil {
			image, digest, pinned := strings.Cut(source.Alias, "@sha256:")
			if !pinned || image == "" || strings.Contains(image, "@") || !fingerprint.MatchString(digest) {
				return errors.New("v1alpha3 disposable OCI instances require a pinned image digest")
			}
		}
	default:
		return errors.New("invalid instance rootLifecycle")
	}
	switch spec.UpdatePolicy {
	case "Manual":
	case "RecreateRoot":
		if spec.RootLifecycle != "Disposable" || (spec.AllowRestart != nil && !*spec.AllowRestart) {
			return errors.New("RecreateRoot requires Disposable root and restart permission")
		}
	default:
		return errors.New("invalid instance updatePolicy")
	}
	if spec.DeletionPolicy != "Retain" &&
		(!lifecyclePreview || spec.DeletionPolicy != "Delete" || spec.RootLifecycle != "Disposable") {
		return errors.New("instance deletionPolicy must be Retain or, in v1alpha3, Delete with a Disposable root")
	}
	if spec.Incus.Config != nil {
		for key, value := range *spec.Incus.Config {
			switch key {
			case "limits.cpu", "limits.memory", "security.protection.delete":
			case "security.secureboot":
				if spec.Incus.Type != api.InstanceTypeVM || !slices.Contains([]string{"true", "false"}, value) {
					return errors.New("security.secureboot requires a VM and string true or false")
				}
			case "oci.entrypoint", "oci.cwd":
				if spec.Incus.Type != api.InstanceTypeContainer || (source != nil && !oci) {
					return errors.New("OCI launch fields require an OCI container")
				}
				if strings.ContainsAny(value, "\r\n\x00") {
					return errors.New("OCI launch fields must be single-line strings")
				}
			case "oci.uid", "oci.gid":
				id, err := strconv.ParseUint(value, 10, 32)
				kind := "UID"
				if key == "oci.gid" {
					kind = "GID"
				}
				if spec.Incus.Type != api.InstanceTypeContainer || (source != nil && !oci) || err != nil || id == 0 || id == 1<<32-1 || strconv.FormatUint(id, 10) != value {
					return fmt.Errorf("OCI process %s must be a nonzero numeric container identity", kind)
				}
			default:
				return errors.New("unsupported instance config key")
			}
		}
	}
	if spec.Incus.Devices != nil {
		for name, device := range *spec.Incus.Devices {
			if !validName(name) || ManagementName(name) || device["type"] != "disk" ||
				!validName(device["pool"]) || !strings.HasPrefix(device["path"], "/") {
				return errors.New("only storage pool disk devices with an absolute guest path are supported")
			}
			source, present := device["source"]
			if present && !validName(source) {
				return errors.New("disk source must name a storage pool volume")
			}
			if ManagementName(source) {
				return errors.New("disk source is reserved for external management")
			}
			if (device["path"] == "/") == present {
				return errors.New("root disks omit source and data disks require a volume source")
			}
			for key := range device {
				if !slices.Contains([]string{"type", "pool", "source", "path", "readonly", "required", "size"}, key) {
					return errors.New("unsupported disk device option")
				}
			}
		}
	}
	if spec.Incus.Profiles != nil {
		seen := map[string]bool{}
		for _, profile := range *spec.Incus.Profiles {
			if !validName(profile) || ManagementName(profile) || seen[profile] {
				return errors.New("invalid or duplicate profile name")
			}
			seen[profile] = true
		}
	}
	return nil
}

func (source ImageSource) valid() bool {
	if source.Type != "image" {
		return false
	}
	if source.Protocol == "" {
		return source.Server == "" && source.Alias == "" && fingerprint.MatchString(source.Fingerprint)
	}
	server, err := url.Parse(source.Server)
	return err == nil && source.Protocol == "oci" && source.Fingerprint == "" &&
		server.Scheme == "https" && server.Hostname() != "" &&
		server.User == nil && server.RawQuery == "" && !server.ForceQuery && server.Fragment == "" &&
		(server.Path == "" || server.Path == "/") &&
		source.Alias != "" && !strings.ContainsAny(source.Alias, " \t\r\n\x00?#")
}

// normalize applies the version gate of the deletion policy. Under v1alpha3 a
// declared volume defaults to Delete and may set Retain or Delete. Older
// versions keep the Retain default, so an existing manifest keeps its meaning,
// and reject an explicit Delete.
func (spec *StorageVolumeSpec) normalize(lifecyclePreview bool) error {
	if !validName(spec.Pool) {
		return errors.New("storage volume requires a valid pool")
	}
	spec.Incus.ContentType = defaultString(spec.Incus.ContentType, "filesystem")
	fallback := "Retain"
	if lifecyclePreview {
		fallback = "Delete"
	}
	spec.DeletionPolicy = defaultString(spec.DeletionPolicy, fallback)
	if spec.Incus.ContentType != "filesystem" || (spec.DeletionPolicy != "Retain" &&
		(!lifecyclePreview || spec.DeletionPolicy != "Delete")) {
		return errors.New("storage volumes must be filesystem volumes; deletionPolicy Delete requires v1alpha3, otherwise Retain")
	}
	if spec.Incus.Config != nil {
		for key, value := range *spec.Incus.Config {
			switch key {
			case "size":
			case "initial.uid", "initial.gid":
				id, err := strconv.ParseUint(value, 10, 32)
				if err != nil || id == 1<<32-1 || strconv.FormatUint(id, 10) != value {
					return errors.New("storage volume initial.uid and initial.gid must be canonical numeric IDs")
				}
			default:
				return errors.New("unsupported storage volume config key")
			}
		}
	}
	return nil
}

func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// derivedBootKey reports native host-start and crash-restart keys. ADR-037
// derives them from powerState and role; authored manifests cannot set them.
func derivedBootKey(key string) bool {
	return strings.HasPrefix(key, "boot.autostart") || key == "boot.autorestart"
}

// takeDerivedBootConfig rejects authored boot keys. Journal snapshots carry the
// previously derived values, which are dropped and derived again.
func (spec *InstanceSpec) takeDerivedBootConfig(journal bool) error {
	if spec.Incus.Config == nil {
		return nil
	}
	cfg := *spec.Incus.Config
	removed := false
	for key := range cfg {
		if !derivedBootKey(key) {
			continue
		}
		if !journal {
			return fmt.Errorf("%s is derived from powerState and cannot be set in incus.config", key)
		}
		removed = true
	}
	if !removed {
		return nil
	}
	cfg = maps.Clone(cfg)
	maps.DeleteFunc(cfg, func(key, _ string) bool { return derivedBootKey(key) })
	if len(cfg) == 0 {
		spec.Incus.Config = nil
	} else {
		spec.Incus.Config = &cfg
	}
	return nil
}

// validateStartPolicy rejects authored start options that contradict the fixed
// values of Running and Stopped (ADR-043).
func (spec InstanceSpec) validateStartPolicy() error {
	switch spec.PowerState {
	case "Running":
		if spec.AutoStart != nil && !*spec.AutoStart || spec.AutoRestart != nil && !*spec.AutoRestart {
			return errors.New("powerState Running fixes autoStart and autoRestart to true")
		}
	case "Stopped":
		if spec.AutoStart != nil && *spec.AutoStart || spec.AutoRestart != nil && *spec.AutoRestart {
			return errors.New("powerState Stopped fixes autoStart and autoRestart to false")
		}
	}
	return nil
}

// validateBoundStartPolicy rejects authored start options on a secret-bound
// Unmanaged instance. The binding is known only after compilation, and the
// same predicate keeps both native switches off in applyBootDefaults.
func (set Set) validateBoundStartPolicy(compiled map[Identity]CompiledInstanceConfig) error {
	for _, inst := range set.Instances {
		id := Identity{Kind: InstanceKind, Project: inst.Metadata.Project, Name: inst.Metadata.Name}
		if inst.Spec.PowerState != "Unmanaged" || compiled[id].Binding == nil {
			continue
		}
		if inst.Spec.AutoStart != nil && *inst.Spec.AutoStart || inst.Spec.AutoRestart != nil && *inst.Spec.AutoRestart {
			return invalidDeclaration(InstanceKind, inst.Metadata, errors.New("secret-bound Unmanaged cannot set autoStart or autoRestart true: the reconciler cannot yet prove a boot or crash occasion for it"))
		}
	}
	return nil
}

// StartPolicy returns the native start options for the powerState matrix of
// ADR-043. Unmanaged takes the authored options and defaults both off.
func (spec InstanceSpec) StartPolicy() (autoStart, autoRestart bool) {
	switch spec.PowerState {
	case "Running":
		return true, true
	case "Stopped":
		return false, false
	default:
		return spec.AutoStart != nil && *spec.AutoStart, spec.AutoRestart != nil && *spec.AutoRestart
	}
}

// applyBootDefaults derives the native start options from the power matrix
// (ADR-043). Management roles always start through Incus. Secret-bound
// workloads keep both switches off, because only the reconciler starts them
// after a fresh broker ACK. An unmanaged instance without start options gets
// no derived keys and keeps the native defaults.
func (set Set) applyBootDefaults(compiled map[Identity]CompiledInstanceConfig) {
	management := make(map[Identity]bool, 2)
	if plan, err := set.managementInstances(); err == nil {
		for _, role := range []Instance{plan.Reconciler, plan.Broker} {
			management[Identity{Kind: InstanceKind, Project: role.Metadata.Project, Name: role.Metadata.Name}] = true
		}
	}
	for i := range set.Instances {
		inst := &set.Instances[i]
		id := Identity{Kind: InstanceKind, Project: inst.Metadata.Project, Name: inst.Metadata.Name}
		autoStart, autoRestart := inst.Spec.StartPolicy()
		switch {
		case management[id]:
			autoStart, autoRestart = true, true
		case compiled[id].Binding != nil:
			autoStart, autoRestart = false, false
		case !autoStart && !autoRestart && inst.Spec.PowerState != "Running" && inst.Spec.PowerState != "Stopped":
			continue
		}
		var cfg map[string]string
		if inst.Spec.Incus.Config != nil {
			cfg = maps.Clone(*inst.Spec.Incus.Config)
		} else {
			cfg = make(map[string]string, 2)
		}
		cfg["boot.autostart"], cfg["boot.autorestart"] = strconv.FormatBool(autoStart), strconv.FormatBool(autoRestart)
		inst.Spec.Incus.Config = &cfg
	}
}

func (ref Reference) identity(project string) (Identity, error) {
	project = defaultString(ref.Project, project)
	if !validName(ref.Name) || ManagementName(ref.Name) || !validName(project) {
		return Identity{}, errors.New("reference requires a valid name and project")
	}
	switch ref.Kind {
	case InstanceKind:
		if ref.Pool != "" || ref.Member != "" {
			return Identity{}, errors.New("only volume references may specify pool or member")
		}
	case StorageVolumeKind:
		if !validName(ref.Pool) {
			return Identity{}, errors.New("volume references require a valid pool")
		}
	default:
		return Identity{}, errors.New("unsupported reference kind")
	}
	return Identity{Kind: ref.Kind, Project: project, Pool: ref.Pool, Name: ref.Name, Member: ref.Member}, nil
}

func (set Set) validate(members []string, allowUnboundAssets bool) error {
	members, err := set.placementMembers(members)
	if err != nil {
		return err
	}
	if err := set.validatePlacement(members); err != nil {
		return err
	}
	if err := set.validateCluster(); err != nil {
		return err
	}
	if err := set.validateScrapeTargets(); err != nil {
		return err
	}
	if err := set.validateDNS(); err != nil {
		return err
	}
	if err := set.validateNetworks(); err != nil {
		return err
	}
	compiled, err := set.compileInstanceConfigurations(allowUnboundAssets)
	if err != nil {
		return err
	}
	if err := set.validateBoundStartPolicy(compiled); err != nil {
		return err
	}
	set.applyBootDefaults(compiled)
	graph := make(map[Identity][]Identity)
	var order []Identity
	add := func(id Identity, member string, refs []Reference) error {
		if ManagementName(id.Name) {
			return errors.New("resource name is reserved for external management")
		}
		if _, exists := graph[id]; exists {
			return fmt.Errorf("duplicate %s identity", id.Kind)
		}
		var dependencies []Identity
		seen := make(map[Identity]bool)
		for _, ref := range refs {
			dependency, err := ref.identity(id.Project)
			if err != nil {
				return err
			}
			if dependency.Kind == StorageVolumeKind && dependency.Member == "" {
				dependency.Member = member
			}
			if seen[dependency] {
				return errors.New("duplicate dependsOn reference")
			}
			dependencies = append(dependencies, dependency)
			seen[dependency] = true
		}
		graph[id] = dependencies
		order = append(order, id)
		return nil
	}

	for _, item := range set.Instances {
		id := Identity{Kind: item.Kind, Project: item.Metadata.Project, Name: item.Metadata.Name}
		if err := add(id, placementMember(item.Spec.Placement), item.Spec.DependsOn); err != nil {
			return &declarationError{id, err}
		}
		if devices := item.Spec.Incus.Devices; devices != nil {
			for _, name := range slices.Sorted(maps.Keys(*devices)) {
				device := (*devices)[name]
				if source := device["source"]; source != "" {
					dependency := Identity{Kind: StorageVolumeKind, Project: id.Project, Pool: device["pool"], Name: source, Member: placementMember(item.Spec.Placement)}
					if !slices.Contains(graph[id], dependency) {
						graph[id] = append(graph[id], dependency)
					}
				}
			}
		}
	}
	for _, item := range set.StorageVolumes {
		id := Identity{Kind: item.Kind, Project: item.Metadata.Project, Pool: item.Spec.Pool, Name: item.Metadata.Name, Member: placementMember(item.Spec.Placement)}
		if err := add(id, placementMember(item.Spec.Placement), item.Spec.DependsOn); err != nil {
			return &declarationError{id, err}
		}
	}

	if set.PruneEnabled() || len(members) != 0 || set.Inclusion.Partial() {
		for _, id := range order {
			for _, dependency := range graph[id] {
				if _, exists := graph[dependency]; !exists && (set.PruneEnabled() || len(members) != 0 || set.Inclusion.Protects(dependency)) {
					return &declarationError{id, fmt.Errorf("undeclared dependency of %s %s/%s", id.Kind, id.Project, id.Name)}
				}
			}
		}
	}

	visiting := make(map[Identity]bool)
	done := make(map[Identity]bool)
	var visit func(Identity) error
	visit = func(id Identity) error {
		dependencies, declared := graph[id]
		if !declared || done[id] {
			return nil
		}
		if visiting[id] {
			return &declarationError{id, fmt.Errorf("dependency cycle involving %s %s/%s", id.Kind, id.Project, id.Name)}
		}
		visiting[id] = true
		for _, dependency := range dependencies {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		delete(visiting, id)
		done[id] = true
		return nil
	}
	for _, id := range order {
		if err := visit(id); err != nil {
			return err
		}
	}
	return nil
}

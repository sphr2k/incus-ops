// Package observer publishes Incus observations and coverage in COSI.
package observer

import (
	"crypto/sha256"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/lxc/incus/v7/shared/api"
)

const Namespace = "ops"

const (
	InstanceType = "ObservedInstances.incus-ops.io"
	VolumeType   = "ObservedVolumes.incus-ops.io"
	ProfileType  = "ObservedProfiles.incus-ops.io"
	NetworkType  = "ObservedNetworks.incus-ops.io"
	CoverageType = "Coverages.incus-ops.io"
)

// Scope is a project and Incus resource type, with a pool for custom volumes.
// In cluster mode Member holds the enrollment ID of the member whose
// inventory covers the scope; it is empty for standalone and cluster-wide
// scopes such as profiles and networks.
type Scope struct {
	Project string
	Kind    resource.Type
	Pool    string
	Member  string
}

type Key struct {
	Scope
	Name string
}

func (k Key) Pointer() resource.Metadata {
	return resource.NewMetadata(Namespace, k.Kind, k.Project+"/"+k.Pool+"/"+k.Name+k.memberSuffix(), resource.VersionUndefined)
}

func (s Scope) CoveragePointer() resource.Metadata {
	return resource.NewMetadata(Namespace, CoverageType, s.Project+"/"+s.Kind+"/"+s.Pool+s.memberSuffix(), resource.VersionUndefined)
}

// memberSuffix keeps standalone IDs unchanged and separates member scopes.
func (s Scope) memberSuffix() string {
	if s.Member == "" {
		return ""
	}
	return "@" + s.Member
}

// inScope reports whether an observation ID of the scope's kind belongs to
// it. A kind has either member scopes only (cluster instances and volumes)
// or one unattributed scope, so a scope without a member takes every ID
// under its prefix, as before member scopes existed.
func inScope(id resource.ID, scope Scope) bool {
	return strings.HasPrefix(id, scope.Project+"/"+scope.Pool+"/") &&
		(scope.Member == "" || strings.HasSuffix(id, scope.memberSuffix()))
}

// Observation identifies the live object and records changes to its effective
// reconciliation inputs. Only the digest of the writable fields enters COSI.
type Observation struct {
	Key
	Digest [32]byte
}

type InstanceSpec struct {
	Observation
	InstanceType string
	Power        api.StatusCode
	Network      NetworkObservation
}

type VolumeSpec struct {
	Observation
	ContentType string
}

type StorageMount struct {
	Pool, Source string
}

type ProfileSpec struct {
	Observation
	StorageMounts []StorageMount
}

type NetworkSpec struct {
	Observation
	NetworkType string
	Managed     bool
}

// CoverageSpec is an authority signal for consumers. Only Complete permits a
// consumer to use the cached observations as evidence for this scope.
type CoverageSpec struct {
	Scope
	Connected   bool
	Complete    bool
	Reason      string
	LastSuccess time.Time
	Resyncs     uint64
	Failures    uint64
	Overflows   uint64
}

func (s InstanceSpec) DeepCopy() InstanceSpec {
	s.Network = s.Network.DeepCopy()
	return s
}
func (s VolumeSpec) DeepCopy() VolumeSpec { return s }
func (s ProfileSpec) DeepCopy() ProfileSpec {
	s.StorageMounts = slices.Clone(s.StorageMounts)
	return s
}
func (s NetworkSpec) DeepCopy() NetworkSpec   { return s }
func (s CoverageSpec) DeepCopy() CoverageSpec { return s }

type instanceExtension struct{}
type volumeExtension struct{}
type profileExtension struct{}
type networkExtension struct{}
type coverageExtension struct{}

func (instanceExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return definition(InstanceType)
}

func (volumeExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return definition(VolumeType)
}

func (profileExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return definition(ProfileType)
}

func (networkExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return definition(NetworkType)
}

func (coverageExtension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return definition(CoverageType)
}

func definition(kind resource.Type) spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: kind, DefaultNamespace: Namespace}
}

type ObservedInstance = typed.Resource[InstanceSpec, instanceExtension]
type ObservedVolume = typed.Resource[VolumeSpec, volumeExtension]
type ObservedProfile = typed.Resource[ProfileSpec, profileExtension]
type ObservedNetwork = typed.Resource[NetworkSpec, networkExtension]
type Coverage = typed.Resource[CoverageSpec, coverageExtension]

func NewCoverage(report CoverageSpec) *Coverage {
	return typed.NewResource[CoverageSpec, coverageExtension](report.CoveragePointer(), report)
}

func instanceItem(key Key, value api.Instance) (resource.Resource, error) {
	// A recursive list can return an Error placeholder when Incus fails to
	// render an instance. Its missing fields would make coverage unsafe.
	if !inProject(key, value.Project) || value.StatusCode == api.Error {
		return nil, errInvalidInventory
	}
	digest, err := InstanceDigest(value)
	return typed.NewResource[InstanceSpec, instanceExtension](key.Pointer(), InstanceSpec{
		Observation:  Observation{key, digest},
		InstanceType: value.Type,
		Power:        value.StatusCode,
		Network:      projectNetwork(value, nil, nil),
	}), err
}

func volumeItem(key Key, value api.StorageVolume) (resource.Resource, error) {
	if !inProject(key, value.Project) || value.Type != "custom" {
		return nil, errInvalidInventory
	}
	digest, err := VolumeDigest(value)
	return typed.NewResource[VolumeSpec, volumeExtension](key.Pointer(), VolumeSpec{
		Observation: Observation{key, digest},
		ContentType: value.ContentType,
	}), err
}

// InstanceDigest normalizes native writable fields for both observer events
// and authoritative deployment readback.
func InstanceDigest(value api.Instance) ([32]byte, error) {
	fields := value.Writable()
	fields.Config = stableConfig(fields.Config)
	// These fields are request controls, never observed configuration.
	fields.Restore = ""
	fields.Stateful = false
	return digestFields(fields)
}

// VolumeDigest uses the same normalization as the volume observer.
func VolumeDigest(value api.StorageVolume) ([32]byte, error) {
	fields := value.Writable()
	fields.Config = stableConfig(fields.Config)
	fields.Restore = ""
	return digestFields(fields)
}

func profileItem(key Key, value api.Profile) (resource.Resource, error) {
	if !inProject(key, value.Project) {
		return nil, errInvalidInventory
	}
	fields := value.Writable()
	fields.Config = stableConfig(fields.Config)
	digest, err := digestFields(fields)
	profile := ProfileSpec{Observation: Observation{key, digest}}
	for _, name := range slices.Sorted(maps.Keys(fields.Devices)) {
		device := fields.Devices[name]
		if device["type"] == "disk" && device["pool"] != "" && device["source"] != "" {
			profile.StorageMounts = append(profile.StorageMounts, StorageMount{Pool: device["pool"], Source: device["source"]})
		}
	}
	return typed.NewResource[ProfileSpec, profileExtension](key.Pointer(), profile), err
}

func networkItem(key Key, value api.Network) (resource.Resource, error) {
	if !inProject(key, value.Project) {
		return nil, errInvalidInventory
	}
	fields := value.Writable()
	fields.Config = stableConfig(fields.Config)
	digest, err := digestFields(fields)
	return typed.NewResource[NetworkSpec, networkExtension](key.Pointer(), NetworkSpec{
		Observation: Observation{key, digest},
		NetworkType: value.Type,
		Managed:     value.Managed,
	}), err
}

func inProject(key Key, project string) bool { return project == "" || project == key.Project }

func stableConfig(config api.ConfigMap) api.ConfigMap {
	configured := make(api.ConfigMap)
	for key, value := range config {
		if !strings.HasPrefix(key, "volatile.") && !strings.HasPrefix(key, "image.") {
			configured[key] = value
		}
	}
	return configured
}

func digestFields(fields any) ([32]byte, error) {
	data, err := json.Marshal(fields)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(data), nil
}

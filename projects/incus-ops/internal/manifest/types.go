// Package manifest decodes local v1alpha1 desired resources. Resolving
// effective project scope, capabilities and ownership requires a live server.
package manifest

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const Version = "incus-ops.io/v1alpha1"
const InstanceVersion = "incus-ops.io/v1alpha2"

type Kind string

const (
	InstanceKind        Kind = "Instance"
	StorageVolumeKind   Kind = "StorageVolume"
	ConfigurationKind   Kind = "Configuration"
	CertificateKind     Kind = "Certificate"
	StoragePoolKind     Kind = "StoragePool"
	ProjectKind         Kind = "Project"
	SecretProviderKind  Kind = "SecretProvider"
	IncusOpsKind        Kind = "IncusOps"
	DNSProviderKind     Kind = "DNSProvider"
	NetworkKind         Kind = "Network"
	ScrapeTargetKind    Kind = "ScrapeTarget"
	ManifestMappingKind Kind = "ManifestMapping"
	IngressKind         Kind = "Ingress"
)

type Metadata struct {
	Name        string            `json:"name"`
	Project     string            `json:"project"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// Identity is the declared identity. Project inheritance is resolved later.
type Identity struct {
	Kind    Kind
	Project string
	Pool    string
	Name    string
	Member  string
}

// IsNativeResource reports whether the key addresses an instance or a
// custom storage volume using the same identity rules as manifest decoding.
func (i Identity) IsNativeResource() bool {
	if !validName(i.Name) || !validName(i.Project) {
		return false
	}
	switch i.Kind {
	case InstanceKind:
		return i.Pool == ""
	case StorageVolumeKind:
		return validName(i.Pool)
	default:
		return false
	}
}

type Reference struct {
	Kind    Kind   `json:"kind"`
	Name    string `json:"name"`
	Project string `json:"project,omitempty"`
	Pool    string `json:"pool,omitempty"`
	Member  string `json:"member,omitempty"`
}

type Object[S any] struct {
	APIVersion string   `json:"apiVersion"`
	Kind       Kind     `json:"kind"`
	Metadata   Metadata `json:"metadata"`
	Spec       S        `json:"spec"`
}

type Instance = Object[InstanceSpec]
type StorageVolume = Object[StorageVolumeSpec]
type Configuration = Object[ConfigurationSpec]
type Certificate = Object[CertificateSpec]
type StoragePool = Object[StoragePoolSpec]

// DirectSecretRef selects one key from a declared same-project SecretProvider
// with an optional RFC 6901 JSON Pointer into a JSON object/array value.
type DirectSecretRef struct {
	Provider string `json:"provider"`
	Key      string `json:"key"`
	Pointer  string `json:"pointer,omitempty"`
}

// CertificateRef selects Chain or PrivateKey from a declared same-project Certificate.
type CertificateRef struct {
	Name string `json:"name"`
	Part string `json:"part"`
}

// ValueFrom selects exactly one external source for an env or file projection.
type ValueFrom struct {
	GitPath        string           `json:"gitPath,omitempty"`
	SecretRef      *DirectSecretRef `json:"secretRef,omitempty"`
	CertificateRef *CertificateRef  `json:"certificateRef,omitempty"`
	Encoding       string           `json:"encoding,omitempty"`
}

// EnvProjection projects one environment variable (always Restart activation).
type EnvProjection struct {
	Value     *string    `json:"value,omitempty"`
	ValueFrom *ValueFrom `json:"valueFrom,omitempty"`
}

// FileProjection projects one outer absolute file or directory tree.
type FileProjection struct {
	Value      *string              `json:"value,omitempty"`
	ValueFrom  *ValueFrom           `json:"valueFrom,omitempty"`
	YAML       json.RawMessage      `json:"yaml,omitempty"`
	JSON       json.RawMessage      `json:"json,omitempty"`
	Tree       map[string]TreeEntry `json:"tree,omitempty"`
	Activation string               `json:"activation,omitempty"`
}

// TreeEntry projects one relative child inside a directory tree (no child activation).
type TreeEntry struct {
	Value              *string                 `json:"value,omitempty"`
	ValueFrom          *ValueFrom              `json:"valueFrom,omitempty"`
	YAML               json.RawMessage         `json:"yaml,omitempty"`
	JSON               json.RawMessage         `json:"json,omitempty"`
	Tree               map[string]TreeEntry    `json:"tree,omitempty"`
	ManifestMappingRef *NamedReference         `json:"manifestMappingRef,omitempty"`
	IngressPolicyRef   *IngressPolicyReference `json:"ingressPolicyRef,omitempty"`
}

type ConfigurationSpec struct {
	Env   map[string]EnvProjection  `json:"env,omitempty"`
	Files map[string]FileProjection `json:"files,omitempty"`
}

type CertificateSpec struct {
	DNSNames       []string       `json:"dnsNames"`
	DNSProviderRef NamedReference `json:"dnsProviderRef"`
}

type StoragePoolSpec struct {
	// Existing selects a pool another writer owns. It is used and verified
	// but never created, marked or changed.
	Existing       bool              `json:"existing,omitempty"`
	DeletionPolicy string            `json:"deletionPolicy"`
	Incus          StoragePoolFields `json:"incus"`
}

type StoragePoolFields struct {
	Driver string `json:"driver"`
}

// InstanceHealth describes which observations count as application health.
type InstanceHealth struct {
	Mode string `json:"mode"`
	Port uint16 `json:"port,omitempty"`
}

// PreStartStep declares one bounded, shell-free initialization command run by
// incus-ops-init before replacing the process with the workload entrypoint.
type PreStartStep struct {
	Name            string            `json:"name"`
	Argv            []string          `json:"argv"`
	WorkingDir      string            `json:"workingDir,omitempty"`
	UnlessExists    string            `json:"unlessExists,omitempty"`
	OnlyIfExists    string            `json:"onlyIfExists,omitempty"`
	Timeout         string            `json:"timeout,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	PassWorkloadEnv *bool             `json:"passWorkloadEnv,omitempty"`
}

type InstanceSpec struct {
	Placement         *Placement             `json:"placement,omitempty"`
	Health            *InstanceHealth        `json:"health,omitempty"`
	RestartOnCrash    *bool                  `json:"restartOnCrash,omitempty"`
	DNS               []DNSPublication       `json:"dns,omitempty"`
	PowerState        string                 `json:"powerState"`
	RootLifecycle     string                 `json:"rootLifecycle"`
	UpdatePolicy      string                 `json:"updatePolicy"`
	DeletionPolicy    string                 `json:"deletionPolicy"`
	AllowRestart      *bool                  `json:"allowRestart,omitempty"`
	DependsOn         []Reference            `json:"dependsOn,omitempty"`
	StoragePool       string                 `json:"storagePool,omitempty"`
	Mounts            map[string]VolumeMount `json:"mounts,omitempty"`
	ConfigurationRefs []NamedReference       `json:"configurationRefs,omitempty"`
	PreStart          []PreStartStep         `json:"preStart,omitempty"`
	RegistryTarget    *policy.RegistryTarget `json:"-"` // Resolved only from an accepted graph.
	Source            *ImageSourceSpec       `json:"source,omitempty"`
	NetworkRef        *NetworkReference      `json:"networkRef,omitempty"`
	IPv4Address       string                 `json:"ipv4Address,omitempty"`
	IPv6Address       string                 `json:"ipv6Address,omitempty"`
	HostPorts         []HostPort             `json:"hostPorts,omitempty"`
	Incus             InstanceFields         `json:"incus"`
}

type VolumeMount struct {
	Volume   string `json:"volume"`
	Path     string `json:"path"`
	Pool     string `json:"pool,omitempty"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

type InstanceFields struct {
	Type         api.InstanceType              `json:"type"`
	Architecture *string                       `json:"architecture,omitempty"`
	Description  *string                       `json:"description,omitempty"`
	Config       *map[string]string            `json:"config,omitempty"`
	Devices      *map[string]map[string]string `json:"devices,omitempty"`
	Profiles     *[]string                     `json:"profiles,omitempty"`
	Source       *ImageSource                  `json:"source,omitempty"`
}

type ImageSource struct {
	Type        string `json:"type"`
	Fingerprint string `json:"fingerprint,omitempty"`
	Protocol    string `json:"protocol,omitempty"`
	Server      string `json:"server,omitempty"`
	Alias       string `json:"alias,omitempty"`
}

type StorageVolumeSpec struct {
	Placement      *Placement          `json:"placement,omitempty"`
	Pool           string              `json:"pool"`
	DeletionPolicy string              `json:"deletionPolicy"`
	DependsOn      []Reference         `json:"dependsOn,omitempty"`
	Incus          StorageVolumeFields `json:"incus"`
}

type StorageVolumeFields struct {
	ContentType string             `json:"content_type"`
	Description *string            `json:"description,omitempty"`
	Config      *map[string]string `json:"config,omitempty"`
}

// CreatePayload maps validated fields to create intent. Update intent must
// preserve the presence information above and merge with the observed object
// before constructing a full Incus PUT.
func (fields InstanceFields) CreatePayload(name string) (api.InstancesPost, bool) {
	if fields.Source == nil {
		return api.InstancesPost{}, false
	}
	source := fields.Source
	payload := api.InstancesPost{
		Name: name,
		Type: fields.Type,
		Source: api.InstanceSource{
			Type: source.Type, Fingerprint: source.Fingerprint,
			Protocol: source.Protocol, Server: source.Server, Alias: source.Alias,
		},
	}
	if fields.Architecture != nil {
		payload.Architecture = *fields.Architecture
	}
	if fields.Description != nil {
		payload.Description = *fields.Description
	}
	if fields.Config != nil {
		payload.Config = maps.Clone(*fields.Config)
	}
	if fields.Devices != nil {
		payload.Devices = make(api.DevicesMap, len(*fields.Devices))
		for name, device := range *fields.Devices {
			payload.Devices[name] = maps.Clone(device)
		}
	}
	if fields.Profiles != nil {
		payload.Profiles = slices.Clone(*fields.Profiles)
	}
	return payload, true
}

func (fields StorageVolumeFields) CreatePayload(name string) api.StorageVolumesPost {
	payload := api.StorageVolumesPost{Name: name, Type: "custom", ContentType: fields.ContentType}
	if fields.Description != nil {
		payload.Description = *fields.Description
	}
	if fields.Config != nil {
		payload.Config = maps.Clone(*fields.Config)
	}
	return payload
}

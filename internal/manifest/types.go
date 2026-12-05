// Package manifest decodes local v1alpha1 desired resources. Resolving
// effective project scope, capabilities and ownership requires a live server.
package manifest

import (
	"maps"
	"slices"

	"github.com/lxc/incus/v7/shared/api"
)

const Version = "incus-ops.io/v1alpha1"

type Kind string

const (
	InstanceKind      Kind = "Instance"
	StorageVolumeKind Kind = "StorageVolume"
	SecretBindingKind Kind = "SecretBinding"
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
}

type Object[S any] struct {
	APIVersion string   `json:"apiVersion"`
	Kind       Kind     `json:"kind"`
	Metadata   Metadata `json:"metadata"`
	Spec       S        `json:"spec"`
}

type Instance = Object[InstanceSpec]
type StorageVolume = Object[StorageVolumeSpec]
type SecretBinding = Object[SecretBindingSpec]

type InstanceSpec struct {
	PowerState     string         `json:"powerState"`
	RootLifecycle  string         `json:"rootLifecycle"`
	UpdatePolicy   string         `json:"updatePolicy"`
	DeletionPolicy string         `json:"deletionPolicy"`
	AllowRestart   *bool          `json:"allowRestart,omitempty"`
	DependsOn      []Reference    `json:"dependsOn,omitempty"`
	Incus          InstanceFields `json:"incus"`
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

type SecretBindingSpec struct {
	InstanceRef    Reference   `json:"instanceRef"`
	Provider       string      `json:"provider"`
	Env            []SecretRef `json:"env"`
	DependsOn      []Reference `json:"dependsOn,omitempty"`
	DeletionPolicy string      `json:"deletionPolicy"`
}

type SecretRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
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

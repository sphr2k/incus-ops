package manifest

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/lxc/incus/v7/shared/api"
)

type Project = Object[ProjectSpec]
type IncusOps = Object[IncusOpsSpec]
type SecretProvider = Object[SecretProviderSpec]

type NamedReference struct {
	Name string `json:"name"`
}

type ProjectSpec struct {
	Incus ProjectFields `json:"incus"`
}

type ProjectFields struct {
	Description string        `json:"description,omitempty"`
	Config      api.ConfigMap `json:"config"`
}

// These paths are part of the opt-in Incus metrics mount contract.
const (
	IncusMetricsVolumePrefix = "ops-incus-metrics-"
	IncusMetricsMount        = "/ops-incus-metrics"
	IncusMetricsSocket       = IncusMetricsMount + "/metrics.sock"
	HandoffVolume            = "ops-bootstrap-state"
	DeploymentStatusMount    = "/ops-deployment-status"
	DeploymentStatusDevice   = "ops-deployment-status"
)

// IncusMetricsVolume keeps a different consumer on a separate socket mount.
func IncusMetricsVolume(consumer string) string {
	name := sha256.Sum256([]byte(consumer))
	return fmt.Sprintf("%s%x", IncusMetricsVolumePrefix, name[:12])
}

type IncusOpsSpec struct {
	Prune           *bool                 `json:"prune,omitempty"`
	ReconcilerRef   NamedReference        `json:"reconcilerRef"`
	BrokerRef       NamedReference        `json:"brokerRef"`
	BrokerProviders []string              `json:"brokerProviders"`
	Credentials     ManagementCredentials `json:"credentials"`
	StatusConsumer  *NamedReference       `json:"statusConsumerRef,omitempty"`
	MetricsConsumer *NamedReference       `json:"metricsConsumerRef,omitempty"`
	ScrapeConsumers []NamedReference      `json:"scrapeDiscoveryConsumerRefs,omitempty"`
}

type ManagementCredentials struct {
	IncusClientCertificate SecretReference  `json:"incusClientCertificate"`
	IncusClientKey         SecretReference  `json:"incusClientKey"`
	GitToken               *SecretReference `json:"gitToken,omitempty"`
}

type SecretProviderSpec struct {
	Type      string         `json:"type"`
	MaxAge    string         `json:"maxAge,omitempty"`
	LocalFile *LocalFileSpec `json:"localFile,omitempty"`
	Doppler   *DopplerSpec   `json:"doppler,omitempty"`
}

type LocalFileSpec struct {
	Volume    string `json:"volume"`
	Directory string `json:"directory"`
	UID       uint32 `json:"uid,omitempty"`
	GID       uint32 `json:"gid,omitempty"`
}

type DopplerSpec struct {
	Project  string          `json:"project"`
	Config   string          `json:"config"`
	TokenRef SecretReference `json:"tokenRef"`
}

type SecretRefreshSpec struct {
	Interval        string `json:"interval"`
	RestartOnChange bool   `json:"restartOnChange,omitempty"`
}

func (spec *SecretRefreshSpec) normalize() error {
	delay, err := time.ParseDuration(spec.Interval)
	if err != nil || delay <= 0 {
		return errors.New("secret refresh requires a positive interval")
	}
	spec.Interval = delay.String()
	return nil
}

// Project config accepts the native features and a narrow, non-host-mount
// restriction set. Incus applies its native defaults to all other keys.
func (spec *ProjectSpec) normalize() error {
	if strings.ContainsRune(spec.Incus.Description, 0) || len(spec.Incus.Description) > 1024 {
		return errors.New("invalid project description")
	}
	for key, value := range spec.Incus.Config {
		switch key {
		case "features.images", "features.profiles", "features.networks", "features.storage.volumes":
			if value == "true" || value == "false" {
				continue
			}
		case "restricted":
			if value == "true" {
				continue
			}
		case "restricted.networks.access", "restricted.networks.uplinks":
			names := strings.Split(value, ",")
			valid := value != ""
			for _, name := range names {
				valid = valid && validName(name) && !ManagementName(name)
			}
			if valid {
				continue
			}
		case "restricted.snapshots", "restricted.backups":
			if value == "allow" || value == "block" {
				continue
			}
		case "restricted.devices.disk":
			if value == "managed" || value == "block" {
				continue
			}
		case "restricted.containers.nesting", "restricted.containers.lowlevel", "restricted.virtual-machines.lowlevel":
			if value == "block" {
				continue
			}
		case "restricted.containers.privilege":
			if value == "unprivileged" || value == "isolated" {
				continue
			}
		}
		return errors.New("unsupported managed Project setting")
	}
	defaults := api.ConfigMap{
		"restricted": "true", "features.images": "true", "features.profiles": "true",
		"features.networks": "false", "features.storage.volumes": "true",
	}
	maps.Copy(defaults, spec.Incus.Config)
	spec.Incus.Config = defaults
	return nil
}

func (spec *IncusOpsSpec) normalize() error {
	if !validName(spec.ReconcilerRef.Name) || !validName(spec.BrokerRef.Name) || spec.ReconcilerRef == spec.BrokerRef {
		return errors.New("two distinct Instance references are required for reconciler and broker")
	}
	if ref := spec.MetricsConsumer; ref != nil &&
		(!validName(ref.Name) || ManagementName(ref.Name) || *ref == spec.ReconcilerRef || *ref == spec.BrokerRef) {
		return errors.New("metrics consumer must select a workload Instance")
	}
	if len(spec.ScrapeConsumers) > 16 {
		return errors.New("too many scrape discovery consumers")
	}
	slices.SortFunc(spec.ScrapeConsumers, func(a, b NamedReference) int { return strings.Compare(a.Name, b.Name) })
	for i, ref := range spec.ScrapeConsumers {
		if !validName(ref.Name) || ManagementName(ref.Name) || ref == spec.ReconcilerRef || ref == spec.BrokerRef ||
			(i > 0 && ref == spec.ScrapeConsumers[i-1]) {
			return errors.New("scrape discovery consumers must select distinct workload Instances")
		}
	}
	if ref := spec.StatusConsumer; ref != nil &&
		(!validName(ref.Name) || ManagementName(ref.Name) || *ref == spec.ReconcilerRef || *ref == spec.BrokerRef) {
		return errors.New("deployment status consumer must select a workload Instance")
	}
	if !spec.Credentials.IncusClientCertificate.valid() || !spec.Credentials.IncusClientKey.valid() ||
		(spec.Credentials.GitToken != nil && !spec.Credentials.GitToken.valid()) {
		return errors.New("management requires valid Incus client and optional Git credential references")
	}
	if len(spec.BrokerProviders) == 0 || len(spec.BrokerProviders) > 64 {
		return errors.New("management must declare its broker providers")
	}
	slices.Sort(spec.BrokerProviders)
	for idx, name := range spec.BrokerProviders {
		if !validName(name) || (idx > 0 && name == spec.BrokerProviders[idx-1]) {
			return errors.New("invalid or duplicate management broker provider")
		}
	}
	return nil
}

func (spec *SecretProviderSpec) normalize() error {
	if spec.MaxAge != "" {
		maxAge, err := time.ParseDuration(spec.MaxAge)
		if spec.Type != "doppler" || err != nil || maxAge <= 0 {
			return errors.New("secret provider maxAge requires a positive Doppler cache duration")
		}
		spec.MaxAge = maxAge.String()
	}
	switch spec.Type {
	case "localFile":
		local := spec.LocalFile
		if spec.Doppler == nil && local != nil && ManagementName(local.Volume) &&
			validName(local.Volume) && local.Directory == path.Clean(local.Directory) && !path.IsAbs(local.Directory) {
			for _, part := range strings.Split(local.Directory, "/") {
				if !validName(part) {
					return errors.New("invalid local credential directory")
				}
			}
			return nil
		}
	case "doppler":
		doppler := spec.Doppler
		if spec.LocalFile == nil && doppler != nil && validName(doppler.Project) && validName(doppler.Config) &&
			doppler.TokenRef.valid() {
			return nil
		}
	}
	return errors.New("invalid secret provider configuration")
}

func (ref SecretReference) valid() bool {
	return validName(ref.Name) && validName(ref.Key)
}

func (set *Set) bindProject(configured string) error {
	project := configured
	if set.Project != nil {
		project = set.Project.Metadata.Name
		if configured != "" && configured != project {
			return errors.New("declared Project does not match the configured project")
		}
	}
	metadata := make([]*Metadata, 0, set.Count())
	metadata = appendMetadata(metadata, set.Instances)
	metadata = appendMetadata(metadata, set.StorageVolumes)
	metadata = appendMetadata(metadata, set.Files)
	metadata = appendMetadata(metadata, set.SecretBindings)
	metadata = appendMetadata(metadata, set.Secrets)
	metadata = appendMetadata(metadata, set.Providers)
	metadata = appendMetadata(metadata, set.DNSProviders)
	metadata = appendMetadata(metadata, set.ScrapeTargets)
	for _, target := range set.ScrapeTargets {
		if configured != "" && target.Metadata.Project != "" && target.Metadata.Project != configured {
			return errors.New("ScrapeTarget must belong to the configured project")
		}
	}
	if set.IncusOps != nil {
		metadata = append(metadata, &set.IncusOps.Metadata)
	}
	for _, meta := range metadata {
		meta.Project = defaultString(meta.Project, project)
		if !validName(meta.Project) {
			return errors.New("metadata requires valid name and project")
		}
		if set.Project != nil && meta.Project != project {
			return errors.New("manifest requires a project in the configured scope")
		}
	}
	return nil
}

func appendMetadata[S any](out []*Metadata, resources []Object[S]) []*Metadata {
	for i := range resources {
		out = append(out, &resources[i].Metadata)
	}
	return out
}

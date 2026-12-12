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

	"github.com/sphr2k/incus-ops/internal/policy"
)

type Project = Object[ProjectSpec]
type IncusOps = Object[IncusOpsSpec]
type SecretProvider = Object[SecretProviderSpec]

const DefaultRefreshInterval = 15 * time.Minute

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
	// ControlAPI enables the authenticated operator control API on the
	// reconciler (ADR-038). It is applied from the accepted revision
	// without a management handoff.
	ControlAPI *ControlAPISpec `json:"controlAPI,omitempty"`
	// Cluster enrolls the members of a cluster-mode deployment. Adding it
	// to a standalone deployment switches the reconciler to cluster mode
	// through the management handoff.
	Cluster *ClusterSpec `json:"cluster,omitempty"`
	// LogLevel sets the stderr log level of the reconciler, its broker and
	// every member broker (debug, info, warn or error; empty keeps the
	// process default). The reconciler applies it to the running roles
	// without a management handoff; it is not part of the management
	// identity.
	LogLevel string `json:"logLevel,omitempty"`
}

type ManagementCredentials struct {
	IncusClientCertificate DirectSecretRef  `json:"incusClientCertificate"`
	IncusClientKey         DirectSecretRef  `json:"incusClientKey"`
	GitToken               *DirectSecretRef `json:"gitToken,omitempty"`
}

type SecretProviderSpec struct {
	Type            string         `json:"type"`
	MaxAge          string         `json:"maxAge,omitempty"`
	RefreshInterval string         `json:"refreshInterval,omitempty"`
	LocalFile       *LocalFileSpec `json:"localFile,omitempty"`
	Doppler         *DopplerSpec   `json:"doppler,omitempty"`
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
	TokenRef DirectSecretRef `json:"tokenRef"`
}

func (ref DirectSecretRef) valid() bool {
	return validName(ref.Provider) && policy.ValidFileKey(ref.Key) && policy.ValidJSONPointer(ref.Pointer)
}

func (ref DirectSecretRef) validDirect() bool {
	return ref.valid() && ref.Pointer == ""
}

// RefreshDuration returns the effective refresh interval (default 15m).
func (spec SecretProviderSpec) RefreshDuration() time.Duration {
	if spec.RefreshInterval == "" {
		return DefaultRefreshInterval
	}
	d, err := time.ParseDuration(spec.RefreshInterval)
	if err != nil || d <= 0 {
		return DefaultRefreshInterval
	}
	return d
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
		case "restricted.devices.proxy":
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
	switch spec.LogLevel {
	case "", "debug", "info", "warn", "error":
	default:
		return errors.New("logLevel must be debug, info, warn or error")
	}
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
	if !spec.Credentials.IncusClientCertificate.validDirect() || !spec.Credentials.IncusClientKey.validDirect() ||
		(spec.Credentials.GitToken != nil && !spec.Credentials.GitToken.validDirect()) {
		return errors.New("management requires valid direct Incus client and optional Git credential references")
	}
	if spec.ControlAPI != nil {
		if err := spec.ControlAPI.normalize(); err != nil {
			return err
		}
	}
	if spec.Cluster != nil {
		if err := spec.Cluster.normalize(); err != nil {
			return err
		}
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
	if spec.RefreshInterval != "" {
		refresh, err := time.ParseDuration(spec.RefreshInterval)
		if err != nil || refresh <= 0 {
			return errors.New("secret provider refreshInterval requires a positive duration")
		}
		spec.RefreshInterval = refresh.String()
	} else {
		spec.RefreshInterval = DefaultRefreshInterval.String()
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
			doppler.TokenRef.validDirect() {
			return nil
		}
	}
	return errors.New("invalid secret provider configuration")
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
	metadata = appendMetadata(metadata, set.Configurations)
	metadata = appendMetadata(metadata, set.Certificates)
	metadata = appendMetadata(metadata, set.Providers)
	metadata = appendMetadata(metadata, set.DNSProviders)
	metadata = appendMetadata(metadata, set.ScrapeTargets)
	metadata = appendMetadata(metadata, set.ManifestMappings)
	for i := range set.Ingresses {
		metadata = append(metadata, &set.Ingresses[i].Metadata)
	}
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

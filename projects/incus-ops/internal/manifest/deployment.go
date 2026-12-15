package manifest

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type IncusOps = Object[IncusOpsSpec]
type SecretProvider = Object[SecretProviderSpec]

const DefaultRefreshInterval = 15 * time.Minute

type NamedReference struct {
	Name string `json:"name"`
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

// The management credential layout is fixed (ADR-044). The volume holds every
// credential the reconciler reads, and only the reconciler mounts it, read-only.
const (
	CredentialsVolume   = "ops-credentials"
	CredentialsMount    = "/ops-credentials"
	IncusClientCertFile = "incus-client.crt"
	IncusClientKeyFile  = "incus-client.key"
	GitTokenFile        = "git-token"
	ProvidersDirectory  = "providers"
)

// CredentialPath returns the path of a file of the credentials volume inside
// the reconciler.
func CredentialPath(file string) string {
	return CredentialsMount + "/" + file
}

// ProviderTokenFile is the volume-relative file that holds the token of a
// Doppler SecretProvider. The name is the provider's name, not a reference.
func ProviderTokenFile(provider string) string {
	return ProvidersDirectory + "/" + provider
}

// IncusMetricsVolume keeps a different consumer on a separate socket mount.
func IncusMetricsVolume(consumer string) string {
	name := sha256.Sum256([]byte(consumer))
	return fmt.Sprintf("%s%x", IncusMetricsVolumePrefix, name[:12])
}

type IncusOpsSpec struct {
	Prune           *bool          `json:"prune,omitempty"`
	ReconcilerRef   NamedReference `json:"reconcilerRef"`
	BrokerRef       NamedReference `json:"brokerRef"`
	BrokerProviders []string       `json:"brokerProviders"`
	// Credentials is the legacy declaration of the management credentials
	// (ADR-044). It is only the migration source of a handoff into the fixed
	// credentials layout and is removed by the breaking release.
	Credentials     *ManagementCredentials `json:"credentials,omitempty"`
	StatusConsumer  *NamedReference        `json:"statusConsumerRef,omitempty"`
	MetricsConsumer *NamedReference        `json:"metricsConsumerRef,omitempty"`
	ScrapeConsumers []NamedReference       `json:"scrapeDiscoveryConsumerRefs,omitempty"`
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
	// DefaultNetwork names the native network of every workload Instance
	// without a networkRef. The management roles always name theirs. It
	// is not part of the management identity.
	DefaultNetwork string `json:"defaultNetwork,omitempty"`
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
	Project string `json:"project"`
	Config  string `json:"config"`
	// TokenRef is the legacy declaration of the provider token. The token of
	// a Doppler provider is read from the credentials layout (ADR-044); the
	// reference is only the migration source.
	TokenRef *DirectSecretRef `json:"tokenRef,omitempty"`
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

func (spec *IncusOpsSpec) normalize() error {
	if spec.DefaultNetwork != "" && (!validName(spec.DefaultNetwork) || ManagementName(spec.DefaultNetwork)) {
		return errors.New("defaultNetwork must name a native network")
	}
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
	if creds := spec.Credentials; creds != nil && (!creds.IncusClientCertificate.validDirect() || !creds.IncusClientKey.validDirect() ||
		(creds.GitToken != nil && !creds.GitToken.validDirect())) {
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
			(doppler.TokenRef == nil || doppler.TokenRef.validDirect()) {
			return nil
		}
	}
	return errors.New("invalid secret provider configuration")
}

// ProjectName is the Incus project of the deployment, the project of its
// IncusOps resource. OpenTofu provisions the project.
func (set Set) ProjectName() string {
	if set.IncusOps != nil {
		return set.IncusOps.Metadata.Project
	}
	return ""
}

func (set *Set) bindProject(configured string) error {
	// Without a configured project, the deployment's project is the one its
	// IncusOps resource names.
	project := configured
	if project == "" && set.IncusOps != nil {
		project = set.IncusOps.Metadata.Project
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
	}
	return nil
}

func appendMetadata[S any](out []*Metadata, resources []Object[S]) []*Metadata {
	for i := range resources {
		out = append(out, &resources[i].Metadata)
	}
	return out
}

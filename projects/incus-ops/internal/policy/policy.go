// Package policy defines the files shared by the reconciler and the broker.
package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	strictjson "sigs.k8s.io/json"
)

const (
	Version       = 1
	BundleFile    = "policy.json"
	SocketFile    = "s.sock"
	Doppler       = "doppler"
	MaxBundleSize = 2 << 20
)

var (
	zoneID    = regexp.MustCompile(`^[a-f0-9]{32}$`)
	bindingID = regexp.MustCompile(`^b-[a-f0-9]{32}$`)
	digest    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	name      = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]*[A-Za-z0-9])?$`)
	ident     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

	ErrMalformed = errors.New("malformed policy document")
	ErrRevision  = errors.New("policy epoch, generation or digest mismatch")
)

type Bundle struct {
	Version    int                 `json:"version"`
	Epoch      uuid.UUID           `json:"epoch"`
	Generation uint64              `json:"generation"`
	Bindings   []Binding           `json:"bindings"`
	Registries []RegistryGrant     `json:"registries,omitempty"`
	DNS        map[string]DNSGrant `json:"dns,omitempty"`
}

// DNSGrant is a management-only projection scoped to one Cloudflare zone.
type DNSGrant struct {
	ZoneID string     `json:"zoneID"`
	Token  Projection `json:"token"`
}

type Binding struct {
	ID              string                `json:"id"`
	ResourceID      uuid.UUID             `json:"resourceId"`
	Project         string                `json:"project"`
	Instance        string                `json:"instance"`
	Provider        string                `json:"provider"`
	Env             map[string]string     `json:"env"`
	Files           map[string]string     `json:"files,omitempty"`
	FileActivations map[string]string     `json:"fileActivations,omitempty"`
	MountRoots      []string              `json:"mountRoots,omitempty"`
	Outputs         map[string]Projection `json:"outputs,omitempty"`
	RefreshInterval time.Duration         `json:"refreshInterval,omitempty"`
}

// HasCertificateOutputs controls startup evidence independently of refresh.
func (b Binding) HasCertificateOutputs() bool {
	for _, projection := range b.Outputs {
		for range projection.CertificateNames {
			return true
		}
	}
	return false
}

type Revision struct {
	Epoch      uuid.UUID `json:"epoch"`
	Generation uint64    `json:"generation"`
	Hash       string    `json:"hash"`
}

type Snapshot struct {
	Bundle   Bundle
	Revision Revision
}

type Ack struct {
	Version int `json:"version"`
	Revision
	Ready       []string  `json:"ready"`
	RefreshedAt time.Time `json:"refreshedAt"`
}

func ValidBindingID(value string) bool { return bindingID.MatchString(value) }
func ValidDigest(value string) bool    { return digest.MatchString(value) }

func ValidEnvName(value string) bool {
	return ident.MatchString(value) && value != "PATH" && !strings.HasPrefix(value, "LD_")
}

func ValidSecretKey(value string) bool { return ident.MatchString(value) }

func (revision Revision) Valid() bool {
	return revision.Epoch != uuid.Nil && revision.Generation != 0 && ValidDigest(revision.Hash)
}

// Fingerprint lets the broker retain binding identity without storing mappings.
func (binding Binding) Fingerprint() string {
	// Scheduling changes leave the existing socket capability intact.
	binding.RefreshInterval = 0
	data, _ := json.Marshal(binding)
	return hash(data)
}

// SameGrant compares two complete grants without their assigned policy ID.
func (binding Binding) SameGrant(other Binding) bool {
	binding.ID, other.ID = "", ""
	return binding.RefreshInterval == other.RefreshInterval && binding.Fingerprint() == other.Fingerprint()
}

func hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (bundle Bundle) validate() error {
	if bundle.Version != Version || bundle.Epoch == uuid.Nil || bundle.Generation == 0 || bundle.Bindings == nil {
		return ErrMalformed
	}
	for provider, grant := range bundle.DNS {
		if !name.MatchString(provider) || !zoneID.MatchString(grant.ZoneID) ||
			(grant.Token.Source.LocalFile == nil && grant.Token.Source.Doppler == nil) {
			return ErrMalformed
		}
		if _, err := grant.Token.Plan(); err != nil {
			return ErrMalformed
		}
	}
	ids := make(map[string]bool, len(bundle.Bindings))
	resources := make(map[uuid.UUID]bool, len(bundle.Bindings))
	workloads := make(map[[2]string]bool, len(bundle.Bindings))
	for _, binding := range bundle.Bindings {
		workload := [2]string{binding.Project, binding.Instance}
		if !ValidBindingID(binding.ID) || binding.ResourceID == uuid.Nil || !name.MatchString(binding.Project) ||
			!name.MatchString(binding.Instance) || binding.Provider != Doppler || len(binding.Env)+len(binding.Files) == 0 ||
			ids[binding.ID] || resources[binding.ResourceID] || workloads[workload] || binding.RefreshInterval < 0 {
			return ErrMalformed
		}
		for variable, key := range binding.Env {
			if !ValidEnvName(variable) || !ValidSecretKey(key) {
				return ErrMalformed
			}
		}
		for target, key := range binding.Files {
			if !ValidSecretFile(target) || !ValidSecretKey(key) {
				return ErrMalformed
			}
		}
		for target, mode := range binding.FileActivations {
			if _, ok := binding.Files[target]; !ok || !ValidActivation(mode) {
				return ErrMalformed
			}
		}
		for _, rootDir := range binding.MountRoots {
			if !ValidSecretFile(rootDir) {
				return ErrMalformed
			}
		}
		used := make(map[string]bool, len(binding.Env)+len(binding.Files))
		for _, key := range binding.Env {
			used[key] = true
		}
		for _, key := range binding.Files {
			used[key] = true
		}
		for key, projection := range binding.Outputs {
			if !used[key] || key != projection.Selector() {
				return ErrMalformed
			}
			if _, err := projection.Plan(); err != nil {
				return ErrMalformed
			}
		}
		ids[binding.ID], resources[binding.ResourceID], workloads[workload] = true, true, true
	}
	registryImages := make(map[[2]string]bool, len(bundle.Registries))
	for _, grant := range bundle.Registries {
		key := [2]string{grant.Target.Project, grant.Target.Image}
		if registryImages[key] || grant.Validate() != nil {
			return ErrMalformed
		}
		registryImages[key] = true
	}
	return CheckRegistryIsolation(bundle.Registries, bundle.Bindings)
}

// Encode normalizes binding order so publishing the same bundle is idempotent.
func (bundle Bundle) Encode() ([]byte, Revision, error) {
	if err := bundle.validate(); err != nil {
		return nil, Revision{}, err
	}
	bundle.Bindings = slices.Clone(bundle.Bindings)
	slices.SortFunc(bundle.Bindings, func(a, b Binding) int { return strings.Compare(a.ID, b.ID) })
	bundle.Registries = slices.Clone(bundle.Registries)
	slices.SortFunc(bundle.Registries, func(a, b RegistryGrant) int {
		if a.Target.Project != b.Target.Project {
			return strings.Compare(a.Target.Project, b.Target.Project)
		}
		return strings.Compare(a.Target.Image, b.Target.Image)
	})
	data, err := json.Marshal(bundle)
	if err != nil || len(data) > MaxBundleSize {
		return nil, Revision{}, ErrMalformed
	}
	return data, Revision{bundle.Epoch, bundle.Generation, hash(data)}, nil
}

func DecodeBundle(data []byte) (Snapshot, error) {
	var bundle Bundle
	if len(data) > MaxBundleSize || DecodeStrict(data, &bundle) != nil || bundle.validate() != nil {
		return Snapshot{}, ErrMalformed
	}
	return Snapshot{bundle, Revision{bundle.Epoch, bundle.Generation, hash(data)}}, nil
}

func DecodeStrict(data []byte, target any) error {
	violations, err := strictjson.UnmarshalStrict(data, target)
	if len(violations) != 0 || err != nil {
		return ErrMalformed
	}
	return nil
}

// Confirm binds permission to start to one published revision and a live broker
// heartbeat. Timestamp freshness can never substitute for revision equality.
func (ack Ack) Confirm(revision Revision, binding string, now time.Time, maxAge time.Duration) error {
	if !ack.Current(revision, now, maxAge) || !slices.Contains(ack.Ready, binding) {
		return ErrRevision
	}
	return nil
}

func (ack Ack) Current(revision Revision, now time.Time, maxAge time.Duration) bool {
	return ack.valid() && ack.Revision == revision && !ack.RefreshedAt.After(now) &&
		maxAge > 0 && now.Sub(ack.RefreshedAt) <= maxAge
}

func (ack Ack) valid() bool {
	if ack.Version != Version || !ack.Valid() || ack.Ready == nil || ack.RefreshedAt.IsZero() {
		return false
	}
	for i, id := range ack.Ready {
		if !ValidBindingID(id) || i > 0 && ack.Ready[i-1] >= id {
			return false
		}
	}
	return true
}

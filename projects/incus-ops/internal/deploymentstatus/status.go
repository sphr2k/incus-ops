// Package deploymentstatus defines the read-only, versioned rollout evidence.
package deploymentstatus

import (
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/redact"
)

const (
	SchemaVersion = 1
	Directory     = "status"
	Filename      = "status.json"
	GuestPath     = "/ops-handoff/" + Directory + "/" + Filename
	MaxBytes      = 2 << 20
	MaxAge        = 30 * time.Second
	MaxAckAge     = 20 * time.Second
)

const (
	// Healthy is an overall state only: the published evidence is current and
	// self-consistently converged. It is weaker than Verified, which requires
	// an exact expectation and independent live checks.
	Healthy       = "Healthy"
	Verified      = "Verified"
	Unhealthy     = "Unhealthy"
	Pending       = "Pending"
	Unknown       = "Unknown"
	NotApplicable = "NotApplicable"
)

// BlockedReason is the source reason of a candidate whose management handoff
// is refused; Source.Detail carries the cause.
const BlockedReason = "management_upgrade_blocked"

const (
	AbsentOrphanReason = "orphaned_instance_absent"
	AbsentVolumeReason = "orphaned_volume_absent"
)

var (
	commitPattern      = regexp.MustCompile(`^[a-f0-9]{40}$`)
	descriptorPattern  = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	fingerprintPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
	versionPattern     = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-dev\.[0-9a-f]{7})?$`) // dev images: v0.41.0-dev.6f214e6
)

func ValidCommit(value string) bool  { return commitPattern.MatchString(value) }
func ValidDigest(value string) bool  { return descriptorPattern.MatchString(value) }
func ValidVersion(value string) bool { return versionPattern.MatchString(value) }

type Condition struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
	// Detail is the redacted, single-line cause of a refused native change
	// (for example the Incus error that names the rejected device). Empty
	// when the reason carries the whole meaning.
	Detail string `json:"detail,omitempty"`
}

type VolumeMaintenance struct {
	ManagementReferenced   int `json:"managementReferenced"`
	ManagementUnreferenced int `json:"managementUnreferenced"`
	Condition
	Protected  int `json:"protected"`
	Desired    int `json:"desired"`
	Referenced int `json:"referenced"`
	Snapshots  int `json:"snapshots"`
	Changed    int `json:"changed"`
	Collected  int `json:"collected"`
}

type Deployment struct {
	VolumeMaintenance *VolumeMaintenance `json:"volumeMaintenance,omitempty"`
	SchemaVersion     int                `json:"schemaVersion"`
	ServerID          uuid.UUID          `json:"serverId"`
	ControllerID      uuid.UUID          `json:"controllerId"`
	Project           string             `json:"project"`
	PublishedAt       time.Time          `json:"publishedAt"`
	ActiveRevision    string             `json:"activeRevision,omitempty"`
	AppliedRevision   string             `json:"appliedRevision,omitempty"`
	Source            Source             `json:"source"`
	Observation       Condition          `json:"observation"`
	Journal           Condition          `json:"journal"`
	Handoff           Condition          `json:"handoff"`
	Release           Release            `json:"release"`
	Broker            Broker             `json:"broker"`
	MemberBrokers     []MemberBroker     `json:"memberBrokers,omitempty"`
	Resources         []Resource         `json:"resources"`
	Conditions        []Condition        `json:"conditions"`
	Overall           *Condition         `json:"overall,omitempty"`
	Verification      *Condition         `json:"verification,omitempty"`
}

type Source struct {
	Condition
	// Detail is the redacted cause behind a blocked source reason.
	Detail            string    `json:"detail,omitempty"`
	CandidateRevision string    `json:"candidateRevision,omitempty"`
	VerifiedAt        time.Time `json:"verifiedAt,omitzero"`
	ValidUntil        time.Time `json:"validUntil,omitzero"`
}

type Release struct {
	Condition
	ManagementIdentity string `json:"managementIdentity,omitempty"`
	PinnedDigest       string `json:"pinnedDigest,omitempty"`
	Version            string `json:"version,omitempty"`
	SourceRevision     string `json:"sourceRevision,omitempty"`
	Roles              []Role `json:"roles"`
}

type Role struct {
	Role           string    `json:"role"`
	Name           string    `json:"name"`
	State          string    `json:"state"`
	Architecture   string    `json:"architecture,omitempty"`
	Fingerprint    string    `json:"fingerprint,omitempty"`
	PlatformDigest string    `json:"platformDigest,omitempty"`
	ObservedAt     time.Time `json:"observedAt,omitzero"`
	StartedAt      time.Time `json:"startedAt,omitzero"`
}

type Broker struct {
	Condition
	PolicyEpoch      uuid.UUID `json:"policyEpoch"`
	PolicyGeneration uint64    `json:"policyGeneration,omitempty"`
	PolicyHash       string    `json:"policyHash,omitempty"`
	Session          uuid.UUID `json:"session"`
	ObservedAt       time.Time `json:"observedAt,omitzero"`
	// Material is whether the reconciler delivered workload material for
	// every binding of the acknowledged policy.
	Material Condition `json:"material,omitzero"`
}

// MemberBroker is the broker of one cluster member other than the original
// one. It serves the bound instances placed on that member.
type MemberBroker struct {
	Condition
	Member           string `json:"member"`
	Release          string `json:"release,omitempty"`
	ReleaseHeld      bool   `json:"releaseHeld,omitempty"`
	PolicyGeneration uint64 `json:"policyGeneration,omitempty"`
	AckFailure       string `json:"ackFailure,omitempty"`
	ClockAheadMS     int64  `json:"clockAheadMs,omitempty"`
}

type Resource struct {
	Kind             string    `json:"kind"`
	Name             string    `json:"name"`
	Project          string    `json:"project,omitempty"`
	Pool             string    `json:"pool,omitempty"`
	Member           string    `json:"member,omitempty"` // records of one name on different members differ
	Accepted         bool      `json:"accepted"`
	AcceptedRevision string    `json:"acceptedRevision,omitempty"`
	Retained         bool      `json:"retained"`
	AppliedRevision  string    `json:"appliedRevision,omitempty"`
	Desired          *Desired  `json:"desired,omitempty"`
	Observed         Observed  `json:"observed"`
	Reconciliation   Condition `json:"reconciliation"`
	Detail           string    `json:"detail,omitempty"`
	Actionable       bool      `json:"actionable,omitempty"`
	NextStep         string    `json:"nextStep,omitempty"`
	Health           Condition `json:"health"`
	Diff             Diff      `json:"diff"`
	// Configuration is the delivery evidence of a running Instance whose
	// configuration comes through the broker.
	Configuration *ConfigurationDelivery `json:"configuration,omitempty"`
	// Certificate is the public lifecycle evidence of an issued Certificate.
	Certificate *CertificateLifecycle `json:"certificate,omitempty"`
}

// Scope states of ConfigurationDelivery.
const (
	// ScopeApplied: the workload has the published configuration of this
	// scope, confirmed by its startup receipt or a confirmed Live update.
	ScopeApplied = "Applied"
	// ScopePublished: a newer generation is published and its activation is
	// due: a restart for the Restart scope, materialization for Live.
	ScopePublished = "Published"
	// ScopeRestartPending: a newer generation is published, and the restart
	// that would apply it is not authorized.
	ScopeRestartPending = "RestartPending"
	// ScopeUnconfirmed: the workload has not confirmed what it started with.
	ScopeUnconfirmed = "Unconfirmed"
	// ScopeUnavailable: the applied generation is known, but the broker could
	// not check for a newer one.
	ScopeUnavailable = "Unavailable"
	// ScopeNotDeclared: the Instance has no configuration in this scope.
	ScopeNotDeclared = "NotDeclared"
)

// ConfigurationDelivery separates what is published from what the workload
// has applied, per activation scope.
type ConfigurationDelivery struct {
	Restart   ScopeDelivery `json:"restart"`
	Live      ScopeDelivery `json:"live"`
	CheckedAt time.Time     `json:"checkedAt,omitzero"`
}

// ScopeDelivery carries generation counters of the current broker session. A
// scope's published generation advances whenever its outputs change; they
// are plain counters, never derived from configuration content, and restart
// with the broker.
type ScopeDelivery struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
	// AppliedGeneration is the generation the workload has.
	AppliedGeneration uint64 `json:"appliedGeneration,omitempty"`
	// PublishedGeneration is the newest generation published. It exceeds
	// AppliedGeneration while an activation is outstanding.
	PublishedGeneration uint64 `json:"publishedGeneration,omitempty"`
}

// CertificateLifecycle carries public facts about an issued certificate. It
// never carries key material or anything derived from it.
type CertificateLifecycle struct {
	Issuance         Condition             `json:"issuance,omitzero"`
	IssuedGeneration string                `json:"issuedGeneration,omitempty"`
	NotAfter         time.Time             `json:"notAfter,omitzero"`
	ObservedAt       time.Time             `json:"observedAt,omitzero"`
	Consumers        []CertificateConsumer `json:"consumers,omitempty"`
}

// CertificateConsumer reports one declared use of a certificate in a
// workload's activation scope. Generations are opaque issuance identifiers.
type CertificateConsumer struct {
	Condition
	Project             string    `json:"project"`
	Instance            string    `json:"instance"`
	Member              string    `json:"member,omitempty"`
	Scope               string    `json:"scope"`
	DeliveredGeneration string    `json:"deliveredGeneration,omitempty"`
	AppliedGeneration   string    `json:"appliedGeneration,omitempty"`
	ObservedAt          time.Time `json:"observedAt,omitzero"`
	FreshUntil          time.Time `json:"freshUntil,omitzero"`
}

const (
	CertificateConsumerStopped   = "certificate_consumer_intentionally_stopped"
	CertificateConsumerUnmanaged = "certificate_consumer_power_unmanaged"
	CertificateConsumerInherited = "certificate_application_inherited_unobserved"
)

func (c CertificateConsumer) ApplicationRequired() bool {
	return c.State != NotApplicable ||
		(c.Reason != CertificateConsumerStopped && c.Reason != CertificateConsumerUnmanaged)
}

func (c CertificateConsumer) current(now, published time.Time) bool {
	return recent(c.ObservedAt, now, MaxAckAge) && !c.ObservedAt.After(published) && now.Before(c.FreshUntil)
}

func (c CertificateConsumer) converged(generation string, now, published time.Time) bool {
	applied := c.State == Verified && c.AppliedGeneration == generation
	inherited := c.State == Unknown && c.Reason == CertificateConsumerInherited && c.AppliedGeneration == ""
	return (applied || inherited) && c.Project != "" && c.Instance != "" &&
		(c.Scope == "Restart" || c.Scope == "Live") &&
		generation != "" && c.DeliveredGeneration == generation &&
		c.current(now, published)
}

// WithCurrentCertificateEvidence expires individual consumer readbacks before
// rendering. The source snapshot remains immutable and retains its lifecycle
// and freshness evidence for strict verification.
func (d Deployment) WithCurrentCertificateEvidence(now time.Time) Deployment {
	copied := false
	for i, resource := range d.Resources {
		if resource.Certificate == nil {
			continue
		}
		certificate := *resource.Certificate
		changed := false
		for j, consumer := range certificate.Consumers {
			if consumer.ObservedAt.IsZero() || consumer.current(now, d.PublishedAt) {
				continue
			}
			if !changed {
				certificate.Consumers = slices.Clone(certificate.Consumers)
				changed = true
			}
			consumer.Condition = Condition{State: Unknown, Reason: "certificate_application_stale"}
			consumer.DeliveredGeneration, consumer.AppliedGeneration = "", ""
			certificate.Consumers[j] = consumer
		}
		if changed {
			if !copied {
				d.Resources = slices.Clone(d.Resources)
				copied = true
			}
			resource.Certificate = &certificate
			if certificate.Issuance.State == Verified {
				resource.Reconciliation = Condition{State: Pending, Reason: "certificate_consumers_pending"}
				resource.Diff = Diff{State: Unknown, Reason: "certificate_application_unverified"}
			}
			resource.AppliedRevision, d.AppliedRevision = "", ""
			d.Resources[i] = resource
		}
	}
	return d
}

type Desired struct {
	InstanceType   string            `json:"instanceType,omitempty"`
	Architecture   string            `json:"architecture,omitempty"`
	PowerState     string            `json:"powerState,omitempty"`
	RootLifecycle  string            `json:"rootLifecycle,omitempty"`
	UpdatePolicy   string            `json:"updatePolicy,omitempty"`
	DeletionPolicy string            `json:"deletionPolicy,omitempty"`
	AllowRestart   *bool             `json:"allowRestart,omitempty"`
	HealthMode     string            `json:"healthMode,omitempty"`
	ContentType    string            `json:"contentType,omitempty"`
	Config         map[string]string `json:"config,omitempty"`
	Profiles       []string          `json:"profiles,omitempty"`
	Dependencies   []string          `json:"dependencies,omitempty"`
}

type Observed struct {
	State  string `json:"state"`
	Digest string `json:"configurationDigest,omitempty"`
	Type   string `json:"type,omitempty"`
	Power  string `json:"power,omitempty"`
}

type Diff struct {
	State  string   `json:"state"`
	Reason string   `json:"reason"`
	Fields []string `json:"fields,omitempty"`
}

func Decode(reader io.Reader) (Deployment, error) {
	data, err := io.ReadAll(io.LimitReader(reader, MaxBytes+1))
	if err != nil || len(data) > MaxBytes {
		return Deployment{}, errors.New("deployment status is unavailable or too large")
	}
	var result Deployment
	if err := json.Unmarshal(data, &result); err != nil {
		return Deployment{}, errors.New("deployment status is invalid JSON")
	}
	if result.SchemaVersion != SchemaVersion || result.ControllerID == uuid.Nil || result.ServerID == uuid.Nil ||
		result.Project == "" || result.PublishedAt.IsZero() {
		return Deployment{}, errors.New("deployment status schema or identity is invalid")
	}
	result.Overall = nil
	result.Verification = nil
	// The writer redacts the detail; a reader never trusts that alone.
	if result.Source.Detail != "" {
		result.Source.Detail = redact.Detail(errors.New(result.Source.Detail))
	}
	return result, nil
}

// Stale reports whether the evidence is too old, or dated in the future, to
// describe the current deployment.
func (d Deployment) Stale(now time.Time) bool { return !recent(d.PublishedAt, now, MaxAge) }

// Summarize derives the overall state from all current evidence. Stale
// evidence is Unknown regardless of its content. Otherwise the most severe of
// the published conditions and a fresh evaluation against the report's own
// active revision and pinned digest wins. Evidence that cannot be evaluated,
// or that carries a condition state this version does not know, is never
// Healthy.
func (d Deployment) Summarize(now time.Time) Condition {
	if d.Stale(now) {
		return Condition{State: Unknown, Reason: "status_stale"}
	}
	evaluable := ValidCommit(d.ActiveRevision) && ValidDigest(d.Release.PinnedDigest)
	worst := Condition{State: Unknown, Reason: "status_unevaluated"}
	if evaluable {
		worst = d.Evaluate(now, d.ActiveRevision, d.Release.PinnedDigest)
	}
	for _, condition := range d.Conditions {
		rank, known := severity(condition.State)
		if !known {
			condition = Condition{State: Unknown, Reason: "status_condition_invalid"}
		}
		if current, _ := severity(worst.State); rank > current {
			worst = condition
		}
	}
	if worst.State == Verified {
		return Condition{State: Healthy, Reason: worst.Reason}
	}
	return worst
}

// severity ranks a condition state from converged to failed. A state this
// version does not know ranks as Unknown and is reported as not known.
func severity(state string) (rank int, known bool) {
	switch state {
	case Verified, NotApplicable:
		return 0, true
	case Pending:
		return 1, true
	case Unknown:
		return 2, true
	case Unhealthy:
		return 3, true
	default:
		return 2, false
	}
}

func recent(timestamp, now time.Time, age time.Duration) bool {
	return !timestamp.IsZero() && !timestamp.After(now) && now.Sub(timestamp) <= age
}

// Evaluate fails closed unless all evidence needed for the exact rollout is
// present. The caller must independently verify current native role identities
// and worker absence before writing a successful verification result.
func (d Deployment) Evaluate(now time.Time, revision, digest string) Condition {
	switch {
	case !ValidCommit(revision) || !ValidDigest(digest):
		return Condition{State: Unknown, Reason: "invalid_expectation"}
	case !recent(d.PublishedAt, now, MaxAge):
		return Condition{State: Unknown, Reason: "status_stale"}
	case d.ActiveRevision != revision:
		return Condition{State: Pending, Reason: "revision_mismatch"}
	case d.Source.Reason == BlockedReason:
		// Fresh evidence proves the reconciler runs; it keeps the active
		// revision and waits for the operator to resolve the candidate.
		return Condition{State: Pending, Reason: BlockedReason}
	case d.Source.State != Verified || d.Source.CandidateRevision != revision ||
		d.Source.ValidUntil.IsZero() || !d.Source.ValidUntil.After(now) ||
		d.Source.VerifiedAt.IsZero() || d.Source.VerifiedAt.After(d.PublishedAt):
		return Condition{State: Unknown, Reason: "source_unverified"}
	case d.Observation.State != Verified:
		return Condition{State: Unknown, Reason: "observation_incomplete"}
	case d.Journal.State != Verified:
		return Condition{State: Unknown, Reason: "journal_unavailable"}
	case d.Handoff.State != Verified:
		return Condition{State: Pending, Reason: "handoff_unverified"}
	case d.Release.State != Verified || !ValidVersion(d.Release.Version) ||
		!ValidCommit(d.Release.SourceRevision) || !ValidDigest(d.Release.PinnedDigest) ||
		!fingerprintPattern.MatchString(d.Release.ManagementIdentity):
		return Condition{State: Unknown, Reason: "release_unverified"}
	case len(d.Release.Roles) != 2 || len(d.Resources) == 0:
		return Condition{State: Unknown, Reason: "roles_unverified"}
	}
	seen := make(map[string]bool, len(d.Release.Roles))
	first := d.Release.Roles[0]
	for _, role := range d.Release.Roles {
		if (role.Role != "reconciler" && role.Role != "broker") || seen[role.Role] ||
			role.Name == "" || (role.Role != first.Role && role.Name == first.Name) ||
			role.Architecture == "" || role.Architecture != first.Architecture ||
			!fingerprintPattern.MatchString(role.Fingerprint) || role.Fingerprint != first.Fingerprint ||
			!ValidDigest(role.PlatformDigest) || role.PlatformDigest != first.PlatformDigest ||
			!recent(role.ObservedAt, now, MaxAge) || role.ObservedAt.After(d.PublishedAt) ||
			role.StartedAt.IsZero() || role.StartedAt.After(role.ObservedAt) {
			return Condition{State: Unknown, Reason: "roles_unverified"}
		}
		if role.State != "Running" {
			return Condition{State: Unhealthy, Reason: "role_not_running"}
		}
		if digest != d.Release.PinnedDigest && digest != role.PlatformDigest {
			return Condition{State: Unhealthy, Reason: "release_digest_mismatch"}
		}
		seen[role.Role] = true
	}
	for _, role := range d.Release.Roles {
		if role.Role == "broker" && d.Broker.ObservedAt.Before(role.StartedAt) {
			return Condition{State: Unknown, Reason: "broker_ack_unverified"}
		}
	}
	if d.Broker.State != Verified || d.Broker.PolicyEpoch == uuid.Nil || d.Broker.Session == uuid.Nil ||
		d.Broker.PolicyGeneration == 0 || !fingerprintPattern.MatchString(d.Broker.PolicyHash) ||
		!recent(d.Broker.ObservedAt, now, MaxAckAge) || d.Broker.ObservedAt.After(d.PublishedAt) {
		return Condition{State: Unknown, Reason: "broker_ack_unverified"}
	}
	// Older reports omit material evidence. For reports that supply it,
	// an acknowledged policy cannot stand in for delivered material.
	if d.Broker.Material != (Condition{}) {
		switch d.Broker.Material.State {
		case Verified, NotApplicable:
		case Unknown, Pending, Unhealthy:
			return d.Broker.Material
		default:
			return Condition{State: Unknown, Reason: "material_unreported"}
		}
	}
	if d.memberBrokersBlock() {
		// Bound instances on that member cannot start or change.
		return Condition{State: Pending, Reason: "member_broker_not_ready"}
	}
	observedRoles := make(map[string]bool, len(d.Release.Roles))
	for _, resource := range d.Resources {
		if !resource.Accepted && resource.Reconciliation.State == Verified &&
			(resource.Retained || provenAbsent(resource)) {
			continue
		}
		if resource.Certificate != nil && len(resource.Certificate.Consumers) > 0 {
			certificate := resource.Certificate
			if certificate.Issuance.State != Verified || certificate.ObservedAt.IsZero() ||
				certificate.ObservedAt.After(d.PublishedAt) || !now.Before(certificate.NotAfter) {
				return Condition{State: Pending, Reason: "certificate_issuance_unverified"}
			}
			for _, consumer := range certificate.Consumers {
				if !consumer.ApplicationRequired() {
					continue
				}
				if !consumer.converged(certificate.IssuedGeneration, now, d.PublishedAt) {
					return Condition{State: Pending, Reason: "certificate_application_unverified"}
				}
			}
		}
		if !resource.Accepted || resource.Reconciliation.State != Verified {
			return Condition{State: Pending, Reason: "resource_not_converged"}
		}
		if resource.Kind == "Instance" {
			for _, role := range d.Release.Roles {
				if resource.Name == role.Name && resource.Project == d.Project {
					observedRoles[role.Role] = true
				}
			}
		}
		if resource.Health.State != Verified && resource.Health.State != NotApplicable {
			return Condition{State: Unhealthy, Reason: "resource_health_unverified"}
		}
	}
	if len(observedRoles) != len(d.Release.Roles) {
		return Condition{State: Unknown, Reason: "role_resources_unverified"}
	}
	if d.AppliedRevision != revision {
		return Condition{State: Pending, Reason: "revision_not_applied"}
	}
	return Condition{State: Verified, Reason: "rollout_converged"}
}

func provenAbsent(resource Resource) bool {
	if resource.Observed.State != "Missing" {
		return false
	}
	switch resource.Kind {
	case "Instance":
		return resource.Reconciliation.Reason == AbsentOrphanReason
	case "StorageVolume":
		return resource.Reconciliation.Reason == AbsentVolumeReason
	default:
		return false
	}
}

func (d Deployment) memberBrokersBlock() bool {
	for _, member := range d.MemberBrokers {
		if member.State != Verified {
			return true
		}
	}
	return false
}

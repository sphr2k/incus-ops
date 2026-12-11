package engine

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// ClusterConfig enrolls the members one reconciler manages in cluster mode.
// Each enrollment binds a member name to its incarnation ID, approved local
// pools and the one broker on that member; the standalone member may leave
// its broker out and keep reaching it over the Unix control socket.
type ClusterConfig struct {
	// StandaloneMember names the member whose enrollment receives every record
	// of a standalone journal. A migration requires it, and a runtime with a
	// TCP broker client requires it on every start: that client must stay the
	// broker of this member's enrollment.
	StandaloneMember string
	Members          []ClusterMember
}

type ClusterMember struct {
	Name       string
	Enrollment uuid.UUID
	Pools      []string
	Broker     brokercontrol.MemberPeer
}

var clusterPoolName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

// Validate checks the enrollment against the reconciler's deployment ID.
// Names and enrollment IDs are unique, every member other than the
// standalone one has exactly one TCP broker bound to its own enrollment, and
// no broker pin, epoch or origin is shared. The standalone member may omit
// its broker: it keeps the broker it had, reached over the Unix control
// socket unless a TCP client is configured.
func (c *ClusterConfig) Validate(deployment uuid.UUID) error {
	return c.validate(deployment, true)
}

// ValidateIssued is Validate for a reconciler that issues every broker's
// control identity from its internal issuer (ADR-041): broker pins are then
// optional, and any pin that is given is still checked.
func (c *ClusterConfig) ValidateIssued(deployment uuid.UUID) error {
	return c.validate(deployment, false)
}

func (c *ClusterConfig) validate(deployment uuid.UUID, requirePins bool) error {
	if deployment == uuid.Nil {
		return errors.New("cluster enrollment requires the controller ID as deployment")
	}
	if _, err := manifest.NewEnrollmentIndex(c.Enrollments()); err != nil {
		return err
	}
	epochs := make(map[uuid.UUID]bool, len(c.Members))
	origins := make(map[string]bool, len(c.Members))
	pins := make(map[brokercontrol.PeerPin]string)
	for _, member := range c.Members {
		if len(member.Pools) == 0 {
			return fmt.Errorf("cluster member %s has no approved pools", member.Name)
		}
		for i, pool := range member.Pools {
			if !clusterPoolName.MatchString(pool) || slices.Contains(member.Pools[:i], pool) {
				return fmt.Errorf("cluster member %s has an invalid or duplicate pool", member.Name)
			}
		}
		broker := member.Broker
		if !member.hasTCPBroker() {
			// The standalone member keeps the broker it had, which the
			// runtime may still reach over its Unix control socket; the
			// reconciler creates no member broker there.
			if member.Name != c.StandaloneMember {
				return fmt.Errorf("cluster member %s has no broker", member.Name)
			}
			continue
		}
		if broker.Deployment != deployment {
			return fmt.Errorf("broker of cluster member %s belongs to another deployment", member.Name)
		}
		if broker.Enrollment != member.Enrollment {
			return fmt.Errorf("broker of cluster member %s is bound to another enrollment", member.Name)
		}
		if broker.Epoch == uuid.Nil || epochs[broker.Epoch] {
			return fmt.Errorf("broker of cluster member %s has a missing or shared epoch", member.Name)
		}
		epochs[broker.Epoch] = true
		if !brokerOrigin(broker.Origin) || origins[broker.Origin] {
			return fmt.Errorf("broker of cluster member %s has an invalid or shared origin", member.Name)
		}
		origins[broker.Origin] = true
		if requirePins && len(broker.Pins) == 0 {
			return fmt.Errorf("broker of cluster member %s has no certificate pin", member.Name)
		}
		for _, pin := range broker.Pins {
			if pin == (brokercontrol.PeerPin{}) {
				return fmt.Errorf("broker of cluster member %s has an empty certificate pin", member.Name)
			}
			if owner, ok := pins[pin]; ok && owner != member.Name {
				return fmt.Errorf("broker certificate pin of cluster member %s is shared with %s", member.Name, owner)
			}
			pins[pin] = member.Name
		}
	}
	if c.StandaloneMember != "" && c.member(c.StandaloneMember) == nil {
		return fmt.Errorf("standalone member %s is not enrolled", c.StandaloneMember)
	}
	return nil
}

func brokerOrigin(origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Path == "" &&
		!u.ForceQuery && u.RawQuery == "" && u.Fragment == ""
}

// hasTCPBroker reports whether the enrollment declares a broker reachable
// over TCP. Only the standalone member may omit it entirely.
func (m ClusterMember) hasTCPBroker() bool {
	return m.Broker.Epoch != uuid.Nil || m.Broker.Origin != "" || len(m.Broker.Pins) != 0
}

func (c *ClusterConfig) member(name string) *ClusterMember {
	for i := range c.Members {
		if c.Members[i].Name == name {
			return &c.Members[i]
		}
	}
	return nil
}

func (c *ClusterConfig) standaloneEnrollment() uuid.UUID {
	if member := c.member(c.StandaloneMember); member != nil {
		return member.Enrollment
	}
	return uuid.Nil
}

// Migration maps a standalone journal to the standalone member's enrollment
// and approved pools.
func (c *ClusterConfig) Migration() journal.ClusterMigration {
	migration := journal.ClusterMigration{Members: c.Enrollments(), Original: c.StandaloneMember}
	if original := c.member(c.StandaloneMember); original != nil {
		migration.Pools = slices.Clone(original.Pools)
	}
	return migration
}

// Enrollments returns the member name to incarnation bindings.
func (c *ClusterConfig) Enrollments() []manifest.MemberEnrollment {
	out := make([]manifest.MemberEnrollment, 0, len(c.Members))
	for _, member := range c.Members {
		out = append(out, manifest.MemberEnrollment{Name: member.Name, ID: member.Enrollment})
	}
	return out
}

// MemberNames returns the enrolled selectors for cluster manifests.
func (c *ClusterConfig) MemberNames() []string {
	out := make([]string, 0, len(c.Members))
	for _, member := range c.Members {
		out = append(out, member.Name)
	}
	slices.Sort(out)
	return out
}

// Peers returns the TCP broker peer of each enrolled member that declares
// one; a standalone member that keeps its Unix-socket broker has none.
func (c *ClusterConfig) Peers() []brokercontrol.MemberPeer {
	out := make([]brokercontrol.MemberPeer, 0, len(c.Members))
	for _, member := range c.Members {
		if !member.hasTCPBroker() {
			continue
		}
		peer := member.Broker
		peer.Pins = slices.Clone(peer.Pins)
		out = append(out, peer)
	}
	return out
}

// clusterConfigFile is the JSON form of the -cluster-config file. The
// deployment of every broker is the reconciler's controller ID.
type clusterConfigFile struct {
	StandaloneMember string `json:"standaloneMember,omitempty"`
	Members          []struct {
		Name       string   `json:"name"`
		Enrollment string   `json:"enrollment"`
		Pools      []string `json:"pools"`
		Broker     *struct {
			Origin string   `json:"origin"`
			Epoch  string   `json:"epoch"`
			Pins   []string `json:"pins,omitempty"`
		} `json:"broker,omitempty"`
	} `json:"members"`
}

const maxClusterConfigBytes = 64 << 10

// ParseClusterConfig reads and validates a cluster enrollment file.
func ParseClusterConfig(r io.Reader, deployment uuid.UUID) (*ClusterConfig, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxClusterConfigBytes+1))
	if err != nil || len(data) > maxClusterConfigBytes {
		return nil, errors.New("cluster config is unreadable or too large")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var file clusterConfigFile
	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("cluster config: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("cluster config has trailing data")
	}
	cfg := &ClusterConfig{StandaloneMember: file.StandaloneMember}
	for _, raw := range file.Members {
		enrollment, err := uuid.Parse(raw.Enrollment)
		if err != nil || enrollment.String() != raw.Enrollment {
			return nil, fmt.Errorf("cluster member %s needs a canonical enrollment UUID", raw.Name)
		}
		member := ClusterMember{Name: raw.Name, Enrollment: enrollment, Pools: raw.Pools}
		if raw.Broker == nil {
			// The original member's broker block is optional: its broker
			// stays the one it had before cluster mode.
			cfg.Members = append(cfg.Members, member)
			continue
		}
		epoch, err := uuid.Parse(raw.Broker.Epoch)
		if err != nil || epoch.String() != raw.Broker.Epoch {
			return nil, fmt.Errorf("broker of cluster member %s needs a canonical epoch UUID", raw.Name)
		}
		member.Broker = brokercontrol.MemberPeer{Deployment: deployment, Enrollment: enrollment, Epoch: epoch, Origin: raw.Broker.Origin}
		for _, value := range raw.Broker.Pins {
			var pin brokercontrol.PeerPin
			if len(value) != hex.EncodedLen(len(pin)) {
				return nil, fmt.Errorf("broker of cluster member %s has an invalid certificate pin", raw.Name)
			}
			if _, err := hex.Decode(pin[:], []byte(value)); err != nil {
				return nil, fmt.Errorf("broker of cluster member %s has an invalid certificate pin", raw.Name)
			}
			member.Broker.Pins = append(member.Broker.Pins, pin)
		}
		cfg.Members = append(cfg.Members, member)
	}
	// Pins are optional here: the runtime requires them unless it issues
	// the broker identities itself (New).
	if err := cfg.ValidateIssued(deployment); err != nil {
		return nil, err
	}
	return cfg, nil
}

// openJournal opens the runtime journal. Without a cluster config this is the
// standalone journal exactly as before. With one, the journal opens in cluster
// mode, and a standalone journal of this binding is migrated first.
func openJournal(ctx context.Context, cfg Config, binding journal.Binding) (*journal.Journal, error) {
	if cfg.Cluster == nil {
		if cfg.InitializeJournal {
			return journal.Initialize(ctx, cfg.JournalPath, binding)
		}
		return journal.Open(ctx, cfg.JournalPath, binding)
	}
	members := cfg.Cluster.Enrollments()
	if cfg.InitializeJournal {
		return journal.InitializeCluster(ctx, cfg.JournalPath, binding, members)
	}
	store, _, err := journal.OpenOrMigrateCluster(ctx, cfg.JournalPath, binding, cfg.Cluster.Migration())
	return store, err
}

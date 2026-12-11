package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// ClusterSpec declares the member enrollment of a deployment in cluster mode
// (IncusOps.spec.cluster). A manifest set that declares it is a cluster
// manifest: every managed Instance and StorageVolume is placed on one of its
// members. The reconciler learns its enrollment from the accepted revision;
// the management handoff and bootstrap stage it as the -cluster-config file.
type ClusterSpec struct {
	// StandaloneMember is the member the deployment ran on before cluster
	// mode. It keeps the management roles, the original broker and every
	// record of the standalone journal.
	StandaloneMember string              `json:"standaloneMember"`
	Members          []ClusterMemberSpec `json:"members"`
}

// ClusterMemberSpec enrolls one Incus cluster member.
type ClusterMemberSpec struct {
	Name string `json:"name"`
	// Enrollment is the canonical UUID of this membership incarnation. The
	// member's Incus config key user.incus-ops.enrollment carries the same
	// value; re-enrolling a member uses a new UUID.
	Enrollment string `json:"enrollment"`
	// Pools are the approved existing local dir pools on this member.
	Pools []string `json:"pools"`
	// Broker is the member's broker. The standalone member keeps its broker
	// on the Unix control socket and declares none; every other member
	// declares one.
	Broker *ClusterBrokerSpec `json:"broker,omitempty"`
}

// ClusterBrokerSpec addresses the broker of a member other than the
// standalone member. None of its fields is secret.
type ClusterBrokerSpec struct {
	// Address is the host:port of the broker's private mTLS control
	// endpoint. The reconciler connects to https://<address>.
	Address string `json:"address"`
	// Epoch is the broker's policy epoch.
	Epoch string `json:"epoch"`
	// Pins are lowercase hex SHA-256 pins of the broker's control
	// certificates.
	Pins []string `json:"pins"`
}

// ClusterConfigName is the file name of the staged enrollment in the
// management handoff directory; the reconciler reads it with -cluster-config.
const ClusterConfigName = "cluster-config.json"

const maxClusterMembers = 64

var (
	clusterPool = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)
	clusterPin  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func canonicalUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

// validBrokerAddress accepts host:port with a numeric port.
func validBrokerAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" || strings.ContainsAny(host, "/?#@ ") {
		return false
	}
	number, err := strconv.Atoi(port)
	return err == nil && number > 0 && number < 65536 && strconv.Itoa(number) == port
}

func (spec *ClusterSpec) normalize() error {
	if len(spec.Members) == 0 || len(spec.Members) > maxClusterMembers {
		return errors.New("cluster requires between 1 and 64 members")
	}
	names := make(map[string]bool, len(spec.Members))
	enrollments := make(map[string]bool, len(spec.Members))
	epochs := make(map[string]bool)
	addresses := make(map[string]bool)
	pins := make(map[string]string)
	for i := range spec.Members {
		member := &spec.Members[i]
		if !placementName.MatchString(member.Name) || names[member.Name] {
			return fmt.Errorf("cluster member %q has an invalid or duplicate name", member.Name)
		}
		names[member.Name] = true
		if !canonicalUUID(member.Enrollment) || enrollments[member.Enrollment] {
			return fmt.Errorf("cluster member %s needs a unique canonical enrollment UUID", member.Name)
		}
		enrollments[member.Enrollment] = true
		if len(member.Pools) == 0 {
			return fmt.Errorf("cluster member %s has no approved pools", member.Name)
		}
		for j, pool := range member.Pools {
			if !clusterPool.MatchString(pool) || slices.Contains(member.Pools[:j], pool) {
				return fmt.Errorf("cluster member %s has an invalid or duplicate pool", member.Name)
			}
		}
		broker := member.Broker
		if member.Name == spec.StandaloneMember {
			if broker != nil {
				return fmt.Errorf("standalone member %s keeps its broker on the control socket and declares none", member.Name)
			}
			continue
		}
		// Until the reconciler issues member broker trust (#500), every
		// other member's broker is addressed and pinned explicitly.
		if broker == nil {
			return fmt.Errorf("cluster member %s has no broker", member.Name)
		}
		if !validBrokerAddress(broker.Address) || addresses[broker.Address] {
			return fmt.Errorf("broker of cluster member %s needs a unique host:port address", member.Name)
		}
		addresses[broker.Address] = true
		if !canonicalUUID(broker.Epoch) || epochs[broker.Epoch] {
			return fmt.Errorf("broker of cluster member %s needs a unique canonical epoch UUID", member.Name)
		}
		epochs[broker.Epoch] = true
		if len(broker.Pins) == 0 {
			return fmt.Errorf("broker of cluster member %s has no certificate pin", member.Name)
		}
		for _, pin := range broker.Pins {
			if !clusterPin.MatchString(pin) {
				return fmt.Errorf("broker of cluster member %s has an invalid certificate pin", member.Name)
			}
			if owner, ok := pins[pin]; ok && owner != member.Name {
				return fmt.Errorf("broker certificate pin of cluster member %s is shared with %s", member.Name, owner)
			}
			pins[pin] = member.Name
		}
	}
	if !names[spec.StandaloneMember] {
		return fmt.Errorf("cluster standalone member %q is not enrolled", spec.StandaloneMember)
	}
	return nil
}

// Cluster returns the declared cluster enrollment, or nil for a standalone
// manifest set.
func (set Set) Cluster() *ClusterSpec {
	if set.IncusOps == nil {
		return nil
	}
	return set.IncusOps.Spec.Cluster
}

// Member returns the enrolled member of that name.
func (spec *ClusterSpec) Member(name string) *ClusterMemberSpec {
	for i := range spec.Members {
		if spec.Members[i].Name == name {
			return &spec.Members[i]
		}
	}
	return nil
}

// Names returns the sorted enrolled member names.
func (spec *ClusterSpec) Names() []string {
	names := make([]string, 0, len(spec.Members))
	for _, member := range spec.Members {
		names = append(names, member.Name)
	}
	slices.Sort(names)
	return names
}

// Enrollments returns the member name to incarnation bindings.
func (spec *ClusterSpec) Enrollments() []MemberEnrollment {
	out := make([]MemberEnrollment, 0, len(spec.Members))
	for _, member := range spec.Members {
		out = append(out, MemberEnrollment{Name: member.Name, ID: uuid.MustParse(member.Enrollment)})
	}
	return out
}

// SameEnrollment reports whether both declarations bind the same member
// names to the same incarnations under the same standalone member. Pools and
// brokers may differ.
func (spec *ClusterSpec) SameEnrollment(other *ClusterSpec) bool {
	if spec == nil || other == nil {
		return spec == other
	}
	key := func(c *ClusterSpec) []string {
		out := []string{c.StandaloneMember}
		for _, member := range c.Members {
			out = append(out, member.Name+"="+member.Enrollment)
		}
		slices.Sort(out[1:])
		return out
	}
	return slices.Equal(key(spec), key(other))
}

// Equal reports whether both declarations are identical.
func (spec *ClusterSpec) Equal(other *ClusterSpec) bool {
	if spec == nil || other == nil {
		return spec == other
	}
	a, errA := json.Marshal(spec)
	b, errB := json.Marshal(other)
	return errA == nil && errB == nil && string(a) == string(b)
}

// SameEnrollments reports whether runtime enrollments match the declaration
// exactly, in any order.
func (spec *ClusterSpec) SameEnrollments(members []MemberEnrollment) bool {
	if len(members) != len(spec.Members) {
		return false
	}
	for _, member := range members {
		declared := spec.Member(member.Name)
		if declared == nil || declared.Enrollment != member.ID.String() {
			return false
		}
	}
	return true
}

// clusterConfigFile is the JSON form of the reconciler's -cluster-config
// file, as engine.ParseClusterConfig reads it. The standalone member omits
// its broker.
type clusterConfigFile struct {
	StandaloneMember string              `json:"standaloneMember"`
	Members          []clusterConfigItem `json:"members"`
}

type clusterConfigItem struct {
	Name       string             `json:"name"`
	Enrollment string             `json:"enrollment"`
	Pools      []string           `json:"pools"`
	Broker     *clusterConfigPeer `json:"broker,omitempty"`
}

type clusterConfigPeer struct {
	Origin string   `json:"origin"`
	Epoch  string   `json:"epoch"`
	Pins   []string `json:"pins"`
}

// ConfigFile renders the -cluster-config file of the declaration. The
// rendering is deterministic, so staging it again is idempotent.
func (spec *ClusterSpec) ConfigFile() ([]byte, error) {
	if spec == nil {
		return nil, errors.New("no cluster declared")
	}
	file := clusterConfigFile{StandaloneMember: spec.StandaloneMember}
	for _, member := range spec.Members {
		item := clusterConfigItem{Name: member.Name, Enrollment: member.Enrollment, Pools: slices.Clone(member.Pools)}
		if broker := member.Broker; broker != nil {
			host, port, err := net.SplitHostPort(broker.Address)
			if err != nil {
				return nil, err
			}
			item.Broker = &clusterConfigPeer{Origin: "https://" + net.JoinHostPort(host, port), Epoch: broker.Epoch, Pins: slices.Clone(broker.Pins)}
		}
		file.Members = append(file.Members, item)
	}
	data, err := json.Marshal(file)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// placementMembers returns the members that placement is validated against.
// A cluster manifest brings its own members; a runtime enrollment must agree
// with it. Without a declaration the runtime's list applies as before.
func (set Set) placementMembers(members []string) ([]string, error) {
	cluster := set.Cluster()
	if cluster == nil {
		return members, nil
	}
	declared := cluster.Names()
	if members == nil {
		return declared, nil
	}
	sorted := slices.Clone(members)
	slices.Sort(sorted)
	if !slices.Equal(sorted, declared) {
		return nil, errors.New("IncusOps.spec.cluster members differ from the runtime's enrolled members")
	}
	return declared, nil
}

// validateCluster checks a cluster manifest beyond placement: the management
// roles stay on the standalone member, cluster mode does not prune, and a
// local volume uses a pool approved on its member.
func (set Set) validateCluster() error {
	cluster := set.Cluster()
	if cluster == nil {
		return nil
	}
	if set.PruneEnabled() {
		return errors.New("a cluster manifest requires IncusOps.spec.prune: false")
	}
	spec := set.IncusOps.Spec
	for _, instance := range set.Instances {
		if instance.Metadata.Project != set.IncusOps.Metadata.Project ||
			(instance.Metadata.Name != spec.ReconcilerRef.Name && instance.Metadata.Name != spec.BrokerRef.Name) {
			continue
		}
		if placementMember(instance.Spec.Placement) != cluster.StandaloneMember {
			return fmt.Errorf("management role %s must be placed on the standalone member %s", instance.Metadata.Name, cluster.StandaloneMember)
		}
	}
	for _, volume := range set.StorageVolumes {
		member := cluster.Member(placementMember(volume.Spec.Placement))
		if member != nil && volume.Spec.Pool != "" && !slices.Contains(member.Pools, volume.Spec.Pool) {
			return fmt.Errorf("storage volume %s uses pool %s, which is not approved on member %s", volume.Metadata.Name, volume.Spec.Pool, member.Name)
		}
	}
	return nil
}

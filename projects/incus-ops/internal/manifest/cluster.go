package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"

	"github.com/google/uuid"
)

// ClusterSpec declares the member enrollment of a deployment in cluster mode
// (IncusOps.spec.cluster). A manifest set that declares it is a cluster
// manifest: every managed Instance and StorageVolume is placed on one of its
// members. Adding it to a standalone deployment switches the reconciler to
// cluster mode through the management handoff; a fresh bootstrap starts the
// reconciler in cluster mode. Nothing in it is secret.
type ClusterSpec struct {
	// StandaloneMember is the member the deployment runs on: the member of
	// the management roles, of the original broker and of every record of a
	// standalone journal.
	StandaloneMember string              `json:"standaloneMember"`
	Members          []ClusterMemberSpec `json:"members"`
}

// ClusterMemberSpec enrolls one Incus cluster member.
type ClusterMemberSpec struct {
	Name string `json:"name"`
	// Enrollment optionally pins the canonical UUID of this membership
	// incarnation. Without it, incus-ops adopts the member's
	// user.incus-ops.enrollment marker or generates one and writes it there,
	// so the member itself persists its incarnation. A declared value must
	// equal an existing marker.
	Enrollment string `json:"enrollment,omitempty"`
	// Pools are the approved existing local pools on this member.
	Pools []string `json:"pools"`
	// Broker addresses the broker of a member other than the standalone
	// member. The standalone member keeps its broker on the Unix control
	// socket and declares none.
	Broker *ClusterBrokerSpec `json:"broker,omitempty"`
}

// ClusterBrokerSpec addresses a member broker. Its policy epoch is derived
// from the member's enrollment and its certificate pins are learned by the
// reconciler, so neither is declared.
type ClusterBrokerSpec struct {
	// Address is the ip:port of the broker's private mTLS control endpoint,
	// an IP literal on the broker role's network.
	Address string `json:"address"`
}

// ClusterConfigName is the file name of the staged enrollment in the
// management handoff directory; the reconciler reads it with -cluster-config.
const ClusterConfigName = "cluster-config.json"

// ClusterEnrollmentKey is the Incus cluster member config key that carries
// the member's enrollment UUID.
const ClusterEnrollmentKey = "user.incus-ops.enrollment"

const maxClusterMembers = 64

var clusterPool = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

// brokerEpochSpace derives member broker epochs from enrollments.
var brokerEpochSpace = uuid.MustParse("6f3c1d2e-9a4b-5c7d-8e1f-2a3b4c5d6e7f")

// placeholderEnrollmentSpace names members whose enrollment is not yet
// resolved, for graph compilation only.
var placeholderEnrollmentSpace = uuid.MustParse("0b8e5f4a-3c2d-5e1f-9a7b-6c5d4e3f2a1b")

func canonicalUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

// brokerAddress parses ip:port with an IP literal and a numeric port.
func brokerAddress(address string) (netip.AddrPort, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return netip.AddrPort{}, err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() {
		return netip.AddrPort{}, errors.New("the broker address needs a unicast IP literal")
	}
	number, err := strconv.Atoi(port)
	if err != nil || number <= 0 || number > 65535 || strconv.Itoa(number) != port {
		return netip.AddrPort{}, errors.New("the broker address needs a port")
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(number)), nil
}

func (spec *ClusterSpec) normalize() error {
	if len(spec.Members) == 0 || len(spec.Members) > maxClusterMembers {
		return errors.New("cluster requires between 1 and 64 members")
	}
	names := make(map[string]bool, len(spec.Members))
	enrollments := make(map[string]bool, len(spec.Members))
	addresses := make(map[netip.AddrPort]bool)
	for i := range spec.Members {
		member := &spec.Members[i]
		if !placementName.MatchString(member.Name) || names[member.Name] {
			return fmt.Errorf("cluster member %q has an invalid or duplicate name", member.Name)
		}
		names[member.Name] = true
		if member.Enrollment != "" {
			if !canonicalUUID(member.Enrollment) || enrollments[member.Enrollment] {
				return fmt.Errorf("cluster member %s needs a unique canonical enrollment UUID", member.Name)
			}
			enrollments[member.Enrollment] = true
		}
		if len(member.Pools) == 0 {
			return fmt.Errorf("cluster member %s has no approved pools", member.Name)
		}
		for j, pool := range member.Pools {
			if !clusterPool.MatchString(pool) || slices.Contains(member.Pools[:j], pool) {
				return fmt.Errorf("cluster member %s has an invalid or duplicate pool", member.Name)
			}
		}
		if member.Name == spec.StandaloneMember {
			if member.Broker != nil {
				return fmt.Errorf("standalone member %s keeps its broker on the control socket and declares none", member.Name)
			}
			continue
		}
		if member.Broker == nil {
			return fmt.Errorf("cluster member %s has no broker", member.Name)
		}
		address, err := brokerAddress(member.Broker.Address)
		if err != nil {
			return fmt.Errorf("broker of cluster member %s: %w", member.Name, err)
		}
		if addresses[address] {
			return fmt.Errorf("broker address of cluster member %s is shared", member.Name)
		}
		addresses[address] = true
		member.Broker.Address = address.String()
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

// CompileEnrollments returns enrollments to compile a graph with before the
// members' enrollments are resolved: declared ones, and a stable
// placeholder for every other member. They never reach a journal.
func (spec *ClusterSpec) CompileEnrollments() []MemberEnrollment {
	out := make([]MemberEnrollment, 0, len(spec.Members))
	for _, member := range spec.Members {
		id := uuid.NewSHA1(placeholderEnrollmentSpace, []byte(member.Name))
		if member.Enrollment != "" {
			id = uuid.MustParse(member.Enrollment)
		}
		out = append(out, MemberEnrollment{Name: member.Name, ID: id})
	}
	return out
}

// SameEnrollment reports whether both declarations enroll the same member
// names under the same standalone member, with no member declared under two
// different enrollments. Pinning the enrollment a member already carries,
// pools and broker addresses may change.
func (spec *ClusterSpec) SameEnrollment(other *ClusterSpec) bool {
	if spec == nil || other == nil {
		return spec == other
	}
	if spec.StandaloneMember != other.StandaloneMember || !slices.Equal(spec.Names(), other.Names()) {
		return false
	}
	for _, member := range spec.Members {
		declared := other.Member(member.Name).Enrollment
		if member.Enrollment != "" && declared != "" && member.Enrollment != declared {
			return false
		}
	}
	return true
}

// RemovedMembers reports the members that other drops from spec, in sorted
// order. Other must keep the standalone member and every remaining member
// unchanged: the same enrollment, approved pools and broker. It reports false
// for any other change, including an added member, a changed enrollment or
// standalone member and the removal of the standalone member.
func (spec *ClusterSpec) RemovedMembers(other *ClusterSpec) ([]string, bool) {
	if spec == nil || other == nil || spec.StandaloneMember != other.StandaloneMember || len(other.Members) >= len(spec.Members) {
		return nil, false
	}
	var removed []string
	for _, member := range spec.Members {
		kept := other.Member(member.Name)
		if kept == nil {
			if member.Name == spec.StandaloneMember {
				return nil, false
			}
			removed = append(removed, member.Name)
			continue
		}
		if member.Enrollment != kept.Enrollment || !slices.Equal(member.Pools, kept.Pools) || !sameBroker(member.Broker, kept.Broker) {
			return nil, false
		}
	}
	for _, member := range other.Members {
		if spec.Member(member.Name) == nil {
			return nil, false
		}
	}
	slices.Sort(removed)
	return removed, len(removed) > 0
}

func sameBroker(a, b *ClusterBrokerSpec) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Address == b.Address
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

// MatchesEnrollments reports whether a runtime enrollment enrolls exactly the
// declared members, and every declared enrollment UUID, in any order.
func (spec *ClusterSpec) MatchesEnrollments(members []MemberEnrollment) bool {
	if len(members) != len(spec.Members) {
		return false
	}
	for _, member := range members {
		declared := spec.Member(member.Name)
		if declared == nil || (declared.Enrollment != "" && declared.Enrollment != member.ID.String()) {
			return false
		}
	}
	return true
}

// BrokerEpoch is the policy epoch of the broker of the member enrolled as
// enrollment. A new enrollment brings a new broker and so a new epoch, and
// the same enrollment always yields the same one.
func BrokerEpoch(enrollment uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(brokerEpochSpace, enrollment[:])
}

// clusterConfigFile is the JSON form of the reconciler's -cluster-config
// file, as engine.ParseClusterConfig reads it. The standalone member omits
// its broker, and pins are left to the reconciler.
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
	Origin string `json:"origin"`
	Epoch  string `json:"epoch"`
}

// ConfigFile renders the -cluster-config file of the declaration under the
// resolved enrollment of every member. The rendering is deterministic, so
// staging it again is idempotent.
func (spec *ClusterSpec) ConfigFile(enrollments map[string]uuid.UUID) ([]byte, error) {
	if spec == nil {
		return nil, errors.New("no cluster declared")
	}
	file := clusterConfigFile{StandaloneMember: spec.StandaloneMember}
	seen := make(map[uuid.UUID]bool, len(spec.Members))
	for _, member := range spec.Members {
		id := enrollments[member.Name]
		if id == uuid.Nil || seen[id] || (member.Enrollment != "" && member.Enrollment != id.String()) {
			return nil, fmt.Errorf("cluster member %s has no resolved enrollment of its own", member.Name)
		}
		seen[id] = true
		item := clusterConfigItem{Name: member.Name, Enrollment: id.String(), Pools: slices.Clone(member.Pools)}
		if broker := member.Broker; broker != nil {
			address, err := brokerAddress(broker.Address)
			if err != nil {
				return nil, err
			}
			item.Broker = &clusterConfigPeer{Origin: "https://" + address.String(), Epoch: BrokerEpoch(id).String()}
		}
		file.Members = append(file.Members, item)
	}
	if len(enrollments) != len(spec.Members) {
		return nil, errors.New("the resolved enrollment names members that are not declared")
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

// validateCluster checks a cluster manifest beyond placement: cluster mode
// does not prune, the management roles stay on the standalone member, a
// local volume uses a pool approved on its member, and member brokers sit on
// a broker role network that spans members.
func (set Set) validateCluster() error {
	cluster := set.Cluster()
	if cluster == nil {
		return nil
	}
	if set.PruneEnabled() {
		return errors.New("a cluster manifest requires IncusOps.spec.prune: false")
	}
	spec := set.IncusOps.Spec
	var broker *Instance
	for i, instance := range set.Instances {
		if instance.Metadata.Project != set.IncusOps.Metadata.Project ||
			(instance.Metadata.Name != spec.ReconcilerRef.Name && instance.Metadata.Name != spec.BrokerRef.Name) {
			continue
		}
		if placementMember(instance.Spec.Placement) != cluster.StandaloneMember {
			return fmt.Errorf("management role %s must be placed on the standalone member %s", instance.Metadata.Name, cluster.StandaloneMember)
		}
		if instance.Metadata.Name == spec.BrokerRef.Name {
			broker = &set.Instances[i]
		}
	}
	for _, volume := range set.StorageVolumes {
		member := cluster.Member(placementMember(volume.Spec.Placement))
		if member != nil && volume.Spec.Pool != "" && !slices.Contains(member.Pools, volume.Spec.Pool) {
			return fmt.Errorf("storage volume %s uses pool %s, which is not approved on member %s", volume.Metadata.Name, volume.Spec.Pool, member.Name)
		}
	}
	if len(cluster.Members) == 1 {
		return nil
	}
	// Each member broker attaches to the broker role's network with its
	// address, and the reconciler dials it there. The network belongs to
	// OpenTofu and must span the members; its type and subnet are verified
	// against the native network, not declared here.
	if broker == nil || broker.Spec.NetworkRef == nil {
		return errors.New("member brokers require a broker role with a networkRef")
	}
	return nil
}

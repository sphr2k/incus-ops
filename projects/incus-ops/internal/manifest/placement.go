package manifest

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/google/uuid"
)

// Placement selects an enrolled member, never an API endpoint or scheduler group.
type Placement struct {
	Member string `json:"member"`
}

var placementName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,62}$`)

func placementMember(p *Placement) string {
	if p == nil {
		return ""
	}
	return p.Member
}

func (set Set) validatePlacement(members []string) error {
	enrolled := make(map[string]bool, len(members))
	for _, member := range members {
		if !placementName.MatchString(member) || enrolled[member] {
			return errors.New("invalid or duplicate enrolled cluster member")
		}
		enrolled[member] = true
	}
	check := func(name string, p *Placement, refs []Reference) error {
		if len(enrolled) == 0 {
			if p != nil {
				return errors.New("placement requires cluster manifest mode")
			}
		} else if p == nil || !enrolled[p.Member] {
			return fmt.Errorf("%s requires placement on an enrolled cluster member", name)
		}
		for _, ref := range refs {
			if ref.Member != "" && (ref.Kind != StorageVolumeKind || !enrolled[ref.Member]) {
				return fmt.Errorf("%s has an invalid member-qualified dependency", name)
			}
		}
		return nil
	}
	for _, instance := range set.Instances {
		if err := check(instance.Metadata.Name, instance.Spec.Placement, instance.Spec.DependsOn); err != nil {
			return invalidDeclaration(InstanceKind, instance.Metadata, err)
		}
	}
	for _, volume := range set.StorageVolumes {
		if err := check(volume.Metadata.Name, volume.Spec.Placement, volume.Spec.DependsOn); err != nil {
			return &declarationError{Identity{Kind: StorageVolumeKind, Project: volume.Metadata.Project, Name: volume.Metadata.Name, Pool: volume.Spec.Pool, Member: placementMember(volume.Spec.Placement)}, err}
		}
	}
	return nil
}

// MemberEnrollment associates a manifest selector with the operator-verified
// incarnation of a native member. This model does not attest live membership.
type MemberEnrollment struct {
	Name string
	ID   uuid.UUID
}

// EnrollmentIndex resolves selectors without trusting IDs from manifests.
type EnrollmentIndex struct {
	byName map[string]uuid.UUID
}

func NewEnrollmentIndex(members []MemberEnrollment) (EnrollmentIndex, error) {
	if len(members) == 0 {
		return EnrollmentIndex{}, errors.New("no enrolled cluster members")
	}
	byName := make(map[string]uuid.UUID, len(members))
	seen := make(map[uuid.UUID]bool, len(members))
	for _, member := range members {
		if !placementName.MatchString(member.Name) || member.ID == uuid.Nil || seen[member.ID] || byName[member.Name] != uuid.Nil {
			return EnrollmentIndex{}, errors.New("invalid or duplicate cluster enrollment")
		}
		byName[member.Name] = member.ID
		seen[member.ID] = true
	}
	return EnrollmentIndex{byName: byName}, nil
}

// LocalVolumeKey replaces a declared member name with its enrollment ID for
// durable storage. Instance identity is project-wide and must not use this path.
func (e EnrollmentIndex) LocalVolumeKey(declared Identity) (Identity, error) {
	id := e.byName[declared.Member]
	if declared.Kind != StorageVolumeKind || !declared.IsNativeResource() || id == uuid.Nil {
		return Identity{}, errors.New("local volume requires an enrolled cluster member")
	}
	declared.Member = id.String()
	return declared, nil
}

// CheckInstancePlacementTransition rejects an in-place move of an instance
// present in both snapshots. Admission must use the authoritative predecessor;
// this check does not replace durable ownership checks for redeclared names.
func CheckInstancePlacementTransition(previous, next Set) error {
	type key struct{ project, name string }
	placements := make(map[key]string, len(previous.Instances))
	for _, instance := range previous.Instances {
		placements[key{instance.Metadata.Project, instance.Metadata.Name}] = placementMember(instance.Spec.Placement)
	}
	for _, instance := range next.Instances {
		if member, exists := placements[key{instance.Metadata.Project, instance.Metadata.Name}]; exists && member != placementMember(instance.Spec.Placement) {
			return fmt.Errorf("instance %s/%s cannot change cluster placement in place", instance.Metadata.Project, instance.Metadata.Name)
		}
	}
	return nil
}

// CheckPlacementTransition rejects any in-place member change of an
// instance or a declared local volume between two accepted snapshots.
func CheckPlacementTransition(previous, next Set) error {
	return errors.Join(CheckInstancePlacementTransition(previous, next), CheckVolumePlacementTransition(previous, next))
}

// CheckVolumePlacementTransition rejects relocating a declared local volume:
// a declaration that leaves its member in the same snapshot in which the same
// (project, pool, name) first appears on another member. Relocation is not
// deletion plus create. Removing a declaration, or declaring an independent
// same-named volume on another member while the original stays, is valid.
func CheckVolumePlacementTransition(previous, next Set) error {
	type local struct{ project, pool, name, member string }
	declared := func(set Set) map[local]bool {
		volumes := make(map[local]bool, len(set.StorageVolumes))
		for _, volume := range set.StorageVolumes {
			volumes[local{volume.Metadata.Project, volume.Spec.Pool, volume.Metadata.Name, placementMember(volume.Spec.Placement)}] = true
		}
		return volumes
	}
	before, after := declared(previous), declared(next)
	for left := range before {
		if after[left] {
			continue
		}
		for arrived := range after {
			if arrived.project == left.project && arrived.pool == left.pool && arrived.name == left.name && !before[arrived] {
				return fmt.Errorf("storage volume %s/%s/%s cannot change cluster placement in place", left.project, left.pool, left.name)
			}
		}
	}
	return nil
}

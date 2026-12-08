package manifest

import (
	"errors"
	"fmt"
	"regexp"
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
			return err
		}
	}
	for _, volume := range set.StorageVolumes {
		if err := check(volume.Metadata.Name, volume.Spec.Placement, volume.Spec.DependsOn); err != nil {
			return err
		}
	}
	return nil
}

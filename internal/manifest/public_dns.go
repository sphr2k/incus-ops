package manifest

import (
	"errors"
	"strings"
)

// PublicDNS explicitly publishes one instance hostname through a separate DNS writer.
type PublicDNS struct {
	Hostname string `json:"hostname"`
}

// ValidDNSName accepts canonical ASCII DNS names without wildcards or a trailing dot.
func ValidDNSName(name string) bool {
	if len(name) > 253 || !strings.Contains(name, ".") || name != strings.ToLower(name) {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' ||
			strings.ContainsFunc(label, func(r rune) bool {
				return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-'
			}) {
			return false
		}
	}
	return true
}

func (set Set) validatePublicDNS() error {
	seen := make(map[string]bool)
	for _, item := range set.Instances {
		if spec := item.Spec.PublicDNS; spec != nil {
			if seen[spec.Hostname] {
				return errors.New("duplicate public DNS hostname")
			}
			seen[spec.Hostname] = true
		}
	}
	return nil
}

package manifest

import (
	"fmt"
	"slices"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// SecretTargetWarnings names the secret and certificate file targets outside
// /dev/shm. Such a target gets a tmpfs disk device, which a restricted Incus
// project may refuse, and the instance then stays stopped (#676). Local
// validation cannot know the project restriction, so it only warns. The
// reconciler checks the project before it changes a running instance.
func (set Set) SecretTargetWarnings() []string {
	var out []string
	for _, configuration := range set.Configurations {
		targets := make([]string, 0, len(configuration.Spec.Files))
		for target := range configuration.Spec.Files {
			targets = append(targets, target)
		}
		slices.Sort(targets)
		for _, target := range targets {
			projection := configuration.Spec.Files[target]
			if policy.IsShmSecretRoot(target) || !secretBacked(projection) {
				continue
			}
			out = append(out, fmt.Sprintf(
				"Configuration %s/%s: secret or certificate file %s is outside /dev/shm; a restricted project may refuse its tmpfs disk. Use /dev/shm/<name> for secret files",
				configuration.Metadata.Project, configuration.Metadata.Name, target))
		}
	}
	return out
}

// secretBacked reports whether a file projection or any child of its tree
// takes its content from a secretRef or certificateRef.
func secretBacked(projection FileProjection) bool {
	if projection.ValueFrom != nil && (projection.ValueFrom.SecretRef != nil || projection.ValueFrom.CertificateRef != nil) {
		return true
	}
	for _, child := range projection.Tree {
		if treeSecretBacked(child) {
			return true
		}
	}
	return false
}

func treeSecretBacked(entry TreeEntry) bool {
	if entry.ValueFrom != nil && (entry.ValueFrom.SecretRef != nil || entry.ValueFrom.CertificateRef != nil) {
		return true
	}
	for _, child := range entry.Tree {
		if treeSecretBacked(child) {
			return true
		}
	}
	return false
}

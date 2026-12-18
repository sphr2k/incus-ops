package manifest

import (
	"fmt"
	"path"
	"slices"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// SecretTargetWarnings names the secret and certificate file targets whose
// mount root is outside /dev/shm. A file mounts its parent directory, a tree
// mounts itself. Such a root gets a tmpfs disk device, which a restricted
// Incus project may refuse, and the instance then stays stopped (#676). Local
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
			if !secretBacked(projection) {
				continue
			}
			root := path.Dir(target)
			if projection.Tree != nil {
				root = target
			}
			if policy.IsShmSecretRoot(root) {
				continue
			}
			out = append(out, fmt.Sprintf(
				"Configuration %s/%s: secret or certificate file %s is outside /dev/shm; a restricted project may refuse its tmpfs disk. Put secret files in a directory under /dev/shm, such as /dev/shm/<app>/<file>",
				configuration.Metadata.Project, configuration.Metadata.Name, target))
		}
	}
	return out
}

// secretBacked reports whether a file projection or any child of its tree
// takes its content from a secretRef or certificateRef.
func secretBacked(projection FileProjection) bool {
	return secretSourced(projection.ValueFrom) || anyTreeSecretBacked(projection.Tree)
}

func anyTreeSecretBacked(tree map[string]TreeEntry) bool {
	for _, entry := range tree {
		if secretSourced(entry.ValueFrom) || anyTreeSecretBacked(entry.Tree) {
			return true
		}
	}
	return false
}

func secretSourced(source *ValueFrom) bool {
	return source != nil && (source.SecretRef != nil || source.CertificateRef != nil)
}

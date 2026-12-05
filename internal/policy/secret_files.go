package policy

import (
	"regexp"
	"strings"
)

const SecretDirectory = "/run/incus-ops/secrets"

var secretFilename = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func ValidSecretFile(target string) bool {
	name, ok := strings.CutPrefix(target, SecretDirectory+"/")
	return ok && secretFilename.MatchString(name)
}

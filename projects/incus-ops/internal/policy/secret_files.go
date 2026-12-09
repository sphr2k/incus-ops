package policy

import (
	"path"
	"strings"
)

const (
	SecretDirectory = "/run/incus-ops/secrets"
	ShmDirectory    = "/dev/shm"
	ShmPrefix       = "/dev/shm/"

	ActivationRestart = "Restart"
	ActivationLive    = "Live"
)

var reservedGuestPrefixes = []string{
	"/ops-init",
	"/ops-launch",
	"/ops-socket",
	"/ops-credentials",
	"/ops-deployment-status",
	"/ops-incus-metrics",
	"/proc",
	"/sys",
	"/dev",
}

func ValidActivation(mode string) bool {
	return mode == "" || mode == ActivationRestart || mode == ActivationLive
}

// ValidSecretFile validates an arbitrary clean absolute guest path for
// secret-bearing files or trees, rejecting traversal and reserved system paths.
func ValidSecretFile(target string) bool {
	if len(target) < 2 || len(target) > 256 || !strings.HasPrefix(target, "/") || target == "/" {
		return false
	}
	if strings.ContainsAny(target, "\\\x00\r\n") || path.Clean(target) != target {
		return false
	}
	for _, reserved := range reservedGuestPrefixes {
		if target == reserved || strings.HasPrefix(target, reserved+"/") {
			if reserved == "/dev" && IsShmSecretRoot(target) {
				continue
			}
			return false
		}
	}
	for part := range strings.SplitSeq(strings.TrimPrefix(target, "/"), "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
		for _, r := range part {
			if r < 0x20 || r == 0x7f {
				return false
			}
		}
	}
	return true
}

// IsShmSecretRoot reports whether target is a clean path strictly inside the
// container's native /dev/shm tmpfs mount (excluding /dev/shm itself).
func IsShmSecretRoot(target string) bool {
	return strings.HasPrefix(target, ShmPrefix) && len(target) > len(ShmPrefix) && path.Clean(target) == target
}

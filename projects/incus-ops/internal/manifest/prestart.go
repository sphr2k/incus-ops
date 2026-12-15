package manifest

import (
	"errors"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	MaxPreStartSteps       = 8
	MaxPreStartArgs        = 64
	MaxPreStartEnv         = 32
	MaxPreStartPathBytes   = 512
	DefaultPreStartTimeout = 30 * time.Second
	MinPreStartTimeout     = time.Second
	MaxPreStartTimeout     = 90 * time.Second
	MaxPreStartTotalTimeout = 90 * time.Second
)

func validPreStartPath(p string) bool {
	if p == "" || len(p) > MaxPreStartPathBytes || !utf8.ValidString(p) ||
		strings.ContainsAny(p, "\x00\r\n") || !path.IsAbs(p) || path.Clean(p) != p {
		return false
	}
	return true
}

func (spec *InstanceSpec) normalizePreStart(oci, management bool) error {
	if len(spec.PreStart) == 0 {
		return nil
	}
	if management {
		return errors.New("management roles do not support preStart")
	}
	if !oci || spec.Incus.Type != api.InstanceTypeContainer {
		return errors.New("preStart requires an OCI container")
	}
	if len(spec.PreStart) > MaxPreStartSteps {
		return errors.New("Instance preStart exceeds step limit")
	}
	seen := make(map[string]bool, len(spec.PreStart))
	var totalTimeout time.Duration
	for i := range spec.PreStart {
		step := &spec.PreStart[i]
		if !validName(step.Name) || seen[step.Name] {
			return errors.New("preStart steps require unique canonical names")
		}
		seen[step.Name] = true
		if len(step.Argv) == 0 || len(step.Argv) > MaxPreStartArgs || step.Argv[0] == "" {
			return errors.New("preStart step requires 1..64 argv entries")
		}
		for _, arg := range step.Argv {
			if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) || len(arg) >= policy.MaxExecString {
				return errors.New("preStart argv contains invalid string")
			}
		}
		if step.WorkingDir != "" && !validPreStartPath(step.WorkingDir) {
			return errors.New("preStart workingDir must be a canonical absolute path")
		}
		if step.UnlessExists != "" && !validPreStartPath(step.UnlessExists) {
			return errors.New("preStart unlessExists must be a canonical absolute path")
		}
		if step.OnlyIfExists != "" && !validPreStartPath(step.OnlyIfExists) {
			return errors.New("preStart onlyIfExists must be a canonical absolute path")
		}
		if step.UnlessExists != "" && step.OnlyIfExists == step.UnlessExists {
			return errors.New("preStart unlessExists and onlyIfExists must not be identical")
		}
		d := DefaultPreStartTimeout
		if step.Timeout == "" {
			step.Timeout = d.String()
		} else {
			var err error
			d, err = time.ParseDuration(step.Timeout)
			if err != nil || d < MinPreStartTimeout || d > MaxPreStartTimeout || d%time.Second != 0 {
				return errors.New("preStart timeout must be a whole-second duration between 1s and 90s")
			}
			step.Timeout = d.String()
		}
		totalTimeout += d
		if totalTimeout > MaxPreStartTotalTimeout {
			return errors.New("total preStart timeout across all steps must not exceed 90s")
		}
		if len(step.Env) > MaxPreStartEnv {
			return errors.New("preStart env exceeds entry limit")
		}
		for k, v := range step.Env {
			if !policy.ValidEnvName(k) || !utf8.ValidString(v) || strings.ContainsRune(v, 0) || len(v) >= policy.MaxExecString {
				return errors.New("preStart env contains invalid key or value")
			}
		}
	}
	return nil
}

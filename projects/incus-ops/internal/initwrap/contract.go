// Package initwrap validates a launch contract and replaces init with the app.
package initwrap

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/sphr2k/incus-ops/internal/policy"
)

const (
	MaxContractBytes = 64 << 10
	maxSocketPath    = 103
	maxExecString    = policy.MaxExecString
)

var (
	ErrContract    = errors.New("invalid or unavailable init launch contract")
	ErrProtocol    = errors.New("broker response does not authorize the launch")
	ErrUnavailable = errors.New("broker resolution unavailable within the startup budget")
	ErrPreStart    = errors.New("a configured preStart initialization step failed")
	ErrExec        = errors.New("could not execute the configured application")
)

const (
	maxPreStartSteps      = 8
	maxPreStartArgs       = 64
	maxPreStartEnv        = 32
	maxPreStartPathBytes  = 512
	minPreStartTimeoutSec = 1
	maxPreStartTimeoutSec = 90
	maxPreStartTotalSec   = 90
)

type PreStartStep struct {
	Name            string            `json:"name"`
	Argv            []string          `json:"argv"`
	WorkingDir      string            `json:"workingDir,omitempty"`
	UnlessExists    string            `json:"unlessExists,omitempty"`
	OnlyIfExists    string            `json:"onlyIfExists,omitempty"`
	TimeoutSeconds  int               `json:"timeoutSeconds"`
	Env             map[string]string `json:"env,omitempty"`
	PassWorkloadEnv bool              `json:"passWorkloadEnv"`
}

type Contract struct {
	Version       int               `json:"version"`
	BindingID     string            `json:"bindingId"`
	MinGeneration uint64            `json:"minGeneration"`
	Socket        string            `json:"socket"`
	Argv          []string          `json:"argv"`
	ExpectedEnv   []string          `json:"expectedEnv"`
	ExpectedFiles []string          `json:"expectedFiles,omitempty"`
	LiveFiles     []string          `json:"liveFiles,omitempty"`
	MountRoots    []string          `json:"mountRoots,omitempty"`
	StaticFiles   map[string]string `json:"staticFiles,omitempty"`
	PreStart      []PreStartStep    `json:"preStart,omitempty"`
}

func readContract(path string) (Contract, error) {
	var contract Contract
	if !absolutePath(path) {
		return contract, ErrContract
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return contract, ErrContract
	}
	defer func() { _ = root.Close() }()
	data, err := policy.ReadFile(root, filepath.Base(path), MaxContractBytes)
	if err != nil {
		return Contract{}, ErrContract
	}
	return DecodeContract(data)
}

func (contract Contract) Encode() ([]byte, error) {
	if err := contract.validate(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(contract)
	if err != nil || len(data) > MaxContractBytes {
		return nil, ErrContract
	}
	return data, nil
}

func DecodeContract(data []byte) (Contract, error) {
	var contract Contract
	if len(data) > MaxContractBytes || !utf8.Valid(data) || policy.DecodeStrict(data, &contract) != nil {
		return Contract{}, ErrContract
	}
	if err := contract.validate(); err != nil {
		return Contract{}, err
	}
	return contract, nil
}

func absolutePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsRune(path, 0)
}

func (contract Contract) validate() error {
	if contract.Version != policy.Version || !policy.ValidBindingID(contract.BindingID) ||
		contract.MinGeneration == 0 || !absolutePath(contract.Socket) ||
		filepath.Base(contract.Socket) != policy.SocketFile || len(contract.Socket) > maxSocketPath ||
		len(contract.Argv) == 0 || contract.Argv[0] == "" || len(contract.ExpectedEnv)+len(contract.ExpectedFiles) == 0 {
		return ErrContract
	}
	for _, arg := range contract.Argv {
		if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) || len(arg) >= maxExecString {
			return ErrContract
		}
	}
	seen := make(map[string]bool, len(contract.ExpectedEnv))
	for _, name := range contract.ExpectedEnv {
		if !policy.ValidEnvName(name) || seen[name] {
			return ErrContract
		}
		seen[name] = true
	}
	expectedFiles := make(map[string]bool, len(contract.ExpectedFiles))
	for _, target := range contract.ExpectedFiles {
		if !policy.ValidSecretFile(target) || seen[target] {
			return ErrContract
		}
		seen[target] = true
		expectedFiles[target] = true
	}
	seenLive := make(map[string]bool, len(contract.LiveFiles))
	for _, target := range contract.LiveFiles {
		if !expectedFiles[target] || seenLive[target] {
			return ErrContract
		}
		seenLive[target] = true
	}
	for _, rootDir := range contract.MountRoots {
		if !policy.ValidSecretFile(rootDir) {
			return ErrContract
		}
	}
	for target, content := range contract.StaticFiles {
		if !policy.ValidSecretFile(target) || expectedFiles[target] || !utf8.ValidString(content) || strings.ContainsRune(content, 0) {
			return ErrContract
		}
	}
	if len(contract.PreStart) > maxPreStartSteps {
		return ErrContract
	}
	seenSteps := make(map[string]bool, len(contract.PreStart))
	totalTimeoutSec := 0
	for _, step := range contract.PreStart {
		if step.Name == "" || len(step.Name) > 63 || seenSteps[step.Name] ||
			!utf8.ValidString(step.Name) || strings.ContainsAny(step.Name, "/\\\x00\r\n") {
			return ErrContract
		}
		seenSteps[step.Name] = true
		if len(step.Argv) == 0 || len(step.Argv) > maxPreStartArgs || step.Argv[0] == "" {
			return ErrContract
		}
		for _, arg := range step.Argv {
			if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) || len(arg) >= maxExecString {
				return ErrContract
			}
		}
		for _, p := range []string{step.WorkingDir, step.UnlessExists, step.OnlyIfExists} {
			if p != "" && (!absolutePath(p) || !utf8.ValidString(p) || len(p) > maxPreStartPathBytes || strings.ContainsAny(p, "\r\n")) {
				return ErrContract
			}
		}
		if step.UnlessExists != "" && step.OnlyIfExists == step.UnlessExists {
			return ErrContract
		}
		if step.TimeoutSeconds < minPreStartTimeoutSec || step.TimeoutSeconds > maxPreStartTimeoutSec {
			return ErrContract
		}
		totalTimeoutSec += step.TimeoutSeconds
		if totalTimeoutSec > maxPreStartTotalSec {
			return ErrContract
		}
		if len(step.Env) > maxPreStartEnv {
			return ErrContract
		}
		for k, v := range step.Env {
			if !policy.ValidEnvName(k) || !utf8.ValidString(v) || strings.ContainsRune(v, 0) || len(v) >= maxExecString {
				return ErrContract
			}
		}
	}
	return nil
}

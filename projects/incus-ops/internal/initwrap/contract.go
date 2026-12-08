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
	ErrExec        = errors.New("could not execute the configured application")
)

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
	return nil
}

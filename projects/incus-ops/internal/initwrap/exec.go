package initwrap

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"

	"github.com/sphr2k/incus-ops/internal/policy"
)

func Run(ctx context.Context, path string) error {
	contract, err := readContract(path)
	if err != nil {
		return err
	}
	program, err := exec.LookPath(contract.Argv[0])
	// PATH comes from the OCI workload. Preserve relative PATH entries when
	// they resolve this workload's own executable and keep CWD unchanged.
	if err != nil && !errors.Is(err, exec.ErrDot) {
		return ErrExec
	}
	values, err := resolve(ctx, contract)
	if err != nil {
		return err
	}
	err = execPrepared(ctx, contract, program, values)
	// Any failure after resolve, including one after the confirmation, leaves
	// the process unreplaced. Withdraw this preparation only; a newer one
	// is not affected.
	if err != nil {
		failStartup(ctx, contract, values.StartupReceipt)
	}
	return err
}

// execPrepared materializes and execs the workload from resolved values. A
// receipt is confirmed once preparation is complete, just before the exec.
func execPrepared(ctx context.Context, contract Contract, program string, values policy.Resolution) error {
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	if len(values.Files) > 0 || len(contract.StaticFiles) > 0 {
		cleanup, err := writeMaterializedFiles(contract.MountRoots, contract.StaticFiles, values.Files, false)
		if err != nil {
			return err
		}
		defer cleanup()
	}
	inherited := os.Environ()
	env := inject(inherited, contract.ExpectedEnv, values.Env)
	if len(contract.PreStart) > 0 {
		if err := runPreStart(ctx, contract.PreStart, inherited, env); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	confirmStartup(ctx, contract, values.StartupReceipt)
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	return replaceProcess(program, contract.Argv, env)
}

func inject(inherited, names []string, values map[string]string) []string {
	env := make([]string, 0, len(inherited)+len(names))
	seen := make(map[string]bool, cap(env))
	for _, entry := range inherited {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if value, replace := values[name]; replace {
			entry = name + "=" + value
		}
		env = append(env, entry)
	}
	for _, name := range names {
		if !seen[name] {
			env = append(env, name+"="+values[name])
		}
	}
	return env
}

// Materialize performs a bounded Live update of authorized secret-bearing files
// inside a running instance using its existing broker Unix socket, then exits.
func Materialize(ctx context.Context, path string) error {
	contract, err := readContract(path)
	if err != nil {
		return err
	}
	if len(contract.LiveFiles) == 0 {
		return nil
	}
	values, err := resolveMaterialize(ctx, contract)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	cleanup, err := writeMaterializedFiles(contract.MountRoots, nil, values.Files, true)
	if err != nil {
		return err
	}
	cleanup()
	return nil
}

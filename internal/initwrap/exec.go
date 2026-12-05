package initwrap

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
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
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	if len(values.Files) > 0 {
		cleanup, err := writeSecretFiles(values.Files)
		if err != nil {
			return err
		}
		defer cleanup()
	}
	env := inject(os.Environ(), contract.ExpectedEnv, values.Env)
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

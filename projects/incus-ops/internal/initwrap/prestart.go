package initwrap

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"time"
)

func runPreStart(ctx context.Context, steps []PreStartStep, inheritedEnv, workloadEnv []string) error {
	for _, step := range steps {
		if ctx.Err() != nil {
			return ErrUnavailable
		}
		if step.UnlessExists != "" {
			_, err := os.Lstat(step.UnlessExists)
			if err == nil {
				continue
			}
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: %s", ErrPreStart, step.Name)
			}
		}
		if step.OnlyIfExists != "" {
			_, err := os.Lstat(step.OnlyIfExists)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("%w: %s", ErrPreStart, step.Name)
			}
		}

		program, err := exec.LookPath(step.Argv[0])
		if err != nil && !errors.Is(err, exec.ErrDot) {
			return fmt.Errorf("%w: %s", ErrPreStart, step.Name)
		}

		baseEnv := inheritedEnv
		if step.PassWorkloadEnv {
			baseEnv = workloadEnv
		}
		stepEnv := baseEnv
		if len(step.Env) > 0 {
			stepEnv = inject(baseEnv, slices.Sorted(maps.Keys(step.Env)), step.Env)
		}

		stepCtx, cancel := context.WithTimeout(ctx, time.Duration(step.TimeoutSeconds)*time.Second)
		cmd := exec.CommandContext(stepCtx, program, step.Argv[1:]...)
		cmd.Args = step.Argv
		cmd.Env = stepEnv
		cmd.Dir = step.WorkingDir
		cmd.Stdin = nil
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		configurePreStartCmd(cmd)

		runErr := cmd.Run()
		cancel()
		if runErr != nil {
			return fmt.Errorf("%w: %s", ErrPreStart, step.Name)
		}
	}
	return nil
}

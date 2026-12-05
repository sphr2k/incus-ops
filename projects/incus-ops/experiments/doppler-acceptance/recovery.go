package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"
)

func proveRecovery(ctx context.Context, native nativeFixture, mode string) error {
	info, err := native.GetConnectionInfo()
	if err != nil {
		return err
	}
	pid := func(name string) int64 {
		state, _, err := native.GetInstanceState(name)
		if err != nil || state.StatusCode != api.Running {
			return 0
		}
		return state.Pid
	}
	crash := func(name string) (int64, error) {
		old := pid(name)
		if old <= 1 {
			return 0, fmt.Errorf("%s has no running fixture process", name)
		}
		return old, syscall.Kill(int(old), syscall.SIGKILL)
	}
	waitNew := func(name string, old int64) error {
		return await(ctx, 70*time.Second, func() bool {
			current := pid(name)
			return current > 1 && current != old
		})
	}
	health := func(status string) bool {
		log, err := instanceFile(native, "ops-reconcile", "/tmp/proof-status.log")
		if err != nil {
			return false
		}
		prefix := []byte(`"Kind":"health","ID":"Instance/` + info.Project + `//` + workload + `","Mode":"Instance","Status":"`)
		index := bytes.LastIndex(log, prefix)
		return index >= 0 && bytes.HasPrefix(log[index+len(prefix):], []byte(status+`"`))
	}
	if err := await(ctx, 35*time.Second, func() bool { return health("Up") }); err != nil {
		return explain(native, "initial Instance health", err)
	}
	if mode == "opt-out" {
		if _, err := crash(workload); err != nil {
			return err
		}
		if err := await(ctx, 35*time.Second, func() bool { return health("Down") && pid(workload) == 0 }); err != nil {
			return explain(native, "crash opt-out and Down health", err)
		}
		log, err := instanceFile(native, "ops-reconcile", "/tmp/proof-status.log")
		if err != nil || !bytes.Contains(log, []byte("crash_restart_disabled")) {
			return errors.New("opt-out did not report crash_restart_disabled")
		}
		fmt.Println("Verified one-shot start, crash opt-out and health changing to Down on Incus 7.7.")
		return nil
	}

	// Repeat exits rapidly enough to exercise the journaled retry delay.
	for i := range 3 {
		start := time.Now()
		old, err := crash(workload)
		if err != nil {
			return err
		}
		if err := waitNew(workload, old); err != nil {
			return explain(native, "bound crash restart", err)
		}
		if i == 2 && time.Since(start) < 3*time.Second {
			return errors.New("repeated crash bypassed start backoff")
		}
	}
	log, err := instanceFile(native, "ops-reconcile", "/tmp/proof-status.log")
	if err != nil || !bytes.Contains(log, []byte("crash_restart_backoff")) {
		return errors.New("repeated exits did not report crash_restart_backoff")
	}
	if err := power(native, "ops-broker", "stop"); err != nil {
		return err
	}
	if err := enableRoleBoot(native, "ops-broker", "20"); err != nil {
		return err
	}
	timer := time.NewTimer(22 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	if _, err := crash(workload); err != nil {
		return err
	}
	if err := await(ctx, 40*time.Second, func() bool { return health("Down") && pid(workload) == 0 }); err != nil {
		return explain(native, "stopped workload without broker authorization", err)
	}
	if pid(workload) != 0 {
		return errors.New("workload started without current broker authorization")
	}
	if err := power(native, "ops-broker", "start"); err != nil {
		return err
	}
	if err := waitNew(workload, 0); err != nil {
		return explain(native, "workload recovery with broker", err)
	}
	// The recovery fixture runs only in the explicitly named disposable VM.
	if err := power(native, "ops-reconcile", "stop"); err != nil {
		return err
	}
	if err := enableRoleBoot(native, "ops-reconcile", "10"); err != nil {
		return err
	}
	if err := power(native, "ops-broker", "stop"); err != nil {
		return err
	}
	if err := power(native, workload, "stop"); err != nil {
		return err
	}
	if err := exec.CommandContext(ctx, "systemctl", "restart", "incus.service").Run(); err != nil {
		return fmt.Errorf("restart disposable Incus daemon: %w", err)
	}
	for _, name := range []string{"ops-broker", "ops-reconcile", workload} {
		if err := waitNew(name, 0); err != nil {
			return explain(native, "daemon restart recovery: "+name, err)
		}
	}
	for _, name := range []string{"ops-broker", "ops-reconcile"} {
		old, err := crash(name)
		if err != nil {
			return err
		}
		if err := waitNew(name, old); err != nil {
			return explain(native, "native management crash recovery: "+name, err)
		}
	}
	if err := await(ctx, 45*time.Second, func() bool { return health("Up") }); err != nil {
		return explain(native, "health after recovery", err)
	}
	fmt.Println("Verified guarded bound crash restarts, repeated-exit backoff, broker denial and recovery, daemon boot and both management crash restarts.")
	return nil
}

func enableRoleBoot(native nativeFixture, name, priority string) error {
	instance, etag, err := native.GetInstance(name)
	if err != nil {
		return err
	}
	config := instance.Writable()
	argv, err := shellquote.Split(config.Config["oci.entrypoint"])
	if err != nil {
		return err
	}
	var runtime []string
	for _, arg := range argv {
		if !strings.HasPrefix(arg, "-initialize-") {
			runtime = append(runtime, arg)
		}
	}
	config.Config["oci.entrypoint"] = shellquote.Join(runtime...)
	config.Config["boot.autostart"], config.Config["boot.autorestart"] = "true", "true"
	config.Config["boot.autostart.priority"] = priority
	return wait(native.UpdateInstance(name, config, etag))
}

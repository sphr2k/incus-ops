package management

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/bootstrap"
	"github.com/sphr2k/incus-ops/internal/brokercontrol"
	pb "github.com/sphr2k/incus-ops/internal/brokercontrol/wire/v1"
	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/managementplan"
	"github.com/sphr2k/incus-ops/internal/policy"
)

type controlStatusReader interface {
	GetStatus(context.Context) (*pb.BrokerStatus, error)
}

type upgradeWorker struct {
	Coordinator
	root          *os.Root
	epoch         uuid.UUID
	rpc           controlStatusReader
	legacyControl bool
	controlMember uuid.UUID
}

// waitReason carries a safe, fixed diagnostic for live upgrade logs.
type waitReason string

func (r waitReason) Error() string { return string(r) }

// workerControl opens the pre-fence connection only when needed. A worker
// resumed after cutover must be able to start with the old role's arguments.
type workerControl struct {
	open   func(context.Context) (*brokercontrol.Client, error)
	client *brokercontrol.Client
}

func (c *workerControl) GetStatus(ctx context.Context) (*pb.BrokerStatus, error) {
	if c.client == nil {
		client, err := c.open(ctx)
		if err != nil {
			return nil, err
		}
		c.client = client
	}
	status, err := c.client.GetStatus(ctx)
	if err != nil {
		// A management settings handoff can move the broker to another
		// network. The next attempt discovers its endpoint again.
		c.Close()
	}
	return status, err
}

func (c *workerControl) Close() {
	if c.client != nil {
		c.client.Close()
		c.client = nil
	}
}

// RunWorker continues the checkpoint independently of both management
// containers. It keeps polling through transient API and readiness failures.
func (c Coordinator) RunWorker(ctx context.Context, scope brokercontrol.Scope, epoch uuid.UUID,
	open func(context.Context) (*brokercontrol.Client, error), output io.Writer,
) error {
	if open == nil || epoch == uuid.Nil || (scope.Valid() && scope.Deployment != c.Owner) {
		return errUpgrade
	}
	root, err := os.OpenRoot(c.Dir)
	if err != nil {
		return errUpgrade
	}
	defer func() { _ = root.Close() }()
	rpc := &workerControl{open: open}
	defer rpc.Close()
	worker := upgradeWorker{Coordinator: c, epoch: epoch, rpc: rpc, root: root,
		legacyControl: !scope.Valid(), controlMember: scope.Member}
	lock, err := policy.LockWriter(worker.root)
	if err != nil {
		return errUpgrade
	}
	defer func() { _ = lock.Close() }()
	p, err := ReadPlan(worker.root)
	if err != nil || p.Owner != c.Owner {
		return errUpgrade
	}
	run, err := worker.admit(ctx, p, output)
	if err != nil {
		return err
	}
	if !run {
		// The old reconciler removes this idle helper and plans again.
		<-ctx.Done()
		return nil
	}
	last := ""
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 90*time.Second)
		next, err := worker.step(attempt, p)
		cancel()
		message := string(p.Phase)
		if err != nil {
			var reason waitReason
			if errors.As(err, &reason) {
				message += " (" + reason.Error() + ")"
			} else {
				message += " (waiting for native operation or readiness)"
			}
		}
		if message != last {
			_, _ = fmt.Fprintln(output, "management upgrade", message)
			last = message
		}
		changed := err == nil && next != p.Phase
		// A fenced RPC worker can persist the pre-stop broker revision
		// without changing phase. Always recover the latest checkpoint.
		p, err = ReadPlan(worker.root)
		if err != nil {
			return err
		}
		if p.Phase == aborted {
			// A newer revision superseded the staged plan.
			_, _ = fmt.Fprintln(output, "management upgrade aborted:", p.Reason)
			<-ctx.Done()
			break
		}
		if changed {
			continue
		}
		if p.Phase == complete {
			// The successor has write authority and stops the helper.
			<-ctx.Done()
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

// admit reports whether this release executes the plan. Before fencing,
// nothing has changed on the roles. A staged plan that this release cannot
// reproduce is aborted with its cause instead of crash-looping the helper.
func (w upgradeWorker) admit(ctx context.Context, p Plan, output io.Writer) (bool, error) {
	if p.Phase == aborted {
		return false, nil
	}
	if _, err := w.readWorker(ctx, p); err != nil {
		return false, errUpgrade
	}
	cause := w.reproduce(p)
	if cause == nil {
		return true, nil
	}
	if p.Phase != staged {
		return false, cause
	}
	lock, err := policy.LockFile(w.root, transitionLock)
	if err != nil {
		return false, errUpgrade
	}
	defer func() { _ = lock.Close() }()
	current, err := ReadPlan(w.root)
	if err != nil || current.Phase != staged || current.Commit != p.Commit || current.To != p.To {
		return false, errUpgrade
	}
	current.Phase, current.Reason = aborted, abortReason(cause)
	if err := writePlan(w.root, current); err != nil {
		return false, err
	}
	_, _ = fmt.Fprintln(output, "management upgrade aborted:", current.Reason)
	return false, nil
}

// reproduce proves that this release can execute the plan as staged.
func (c Coordinator) reproduce(p Plan) error {
	if p.From != c.Identity || p.Bootstrap != c.Bootstrap {
		return fmt.Errorf("%w: the plan was staged for another active management identity or bootstrap", errUpgrade)
	}
	_, err := p.Desired()
	return err
}

func (w upgradeWorker) step(ctx context.Context, p Plan) (phase, error) {
	save := func(next phase) (phase, error) {
		p.Phase = next
		return next, writePlan(w.root, p)
	}
	switch p.Phase {
	case complete:
		return complete, nil
	case staged:
		if !validBootstrapMarker(w.root, p, p.From) || w.Writer.LocalOCIImage(ctx, p.ToImage, p.Architecture, true) != nil ||
			w.Writer.CheckVolumeProject(ctx) != nil {
			return p.Phase, waitReason("initial handoff checks failed")
		}
		set, err := snapshotSet(p)
		if err != nil {
			return p.Phase, err
		}
		for _, r := range p.roles() {
			live, _, err := readRole(ctx, w.Writer, p, r)
			if err != nil || live.Config["volatile.base_image"] != p.FromImage ||
				verifyVolumes(ctx, w.Writer, p, live) != nil || w.Writer.CheckRebuild(ctx, r.name) != nil {
				return p.Phase, waitReason("original management role failed verification")
			}
			// Copy the credentials into the fixed layout before fencing. The
			// running roles are untouched, and a failure only waits.
			if r.mode == "reconcile" {
				if err := stageCredentials(ctx, w.Writer, p, set, live); err != nil {
					return p.Phase, err
				}
			}
			// Prove before fencing that the migration is possible and yields
			// a layout this worker accepts.
			argv, err := roleArgs(live, r.mode)
			if err != nil {
				return p.Phase, err
			}
			migrated, devices, err := migrateCredentials(r.mode, argv, live.Devices, set)
			if err != nil {
				return p.Phase, fmt.Errorf("%w: provider credentials of role %s cannot be migrated", errUpgrade, r.name)
			}
			if err := migratedRoleMatches(live, p, r, migrated, devices); err != nil {
				return p.Phase, err
			}
			target := *live
			target.Devices = devices
			if err := verifyVolumes(ctx, w.Writer, p, &target); err != nil {
				return p.Phase, err
			}
		}
		if err := w.checkNetworks(ctx, p); err != nil {
			return p.Phase, err
		}
		if err := w.checkCluster(ctx, p); err != nil {
			return p.Phase, waitReason("cluster configuration failed verification")
		}
		// Mark the members with their enrollment while the old reconciler
		// still runs: a marker does not change it, and a failure leaves the
		// deployment untouched.
		if err := w.markMembers(ctx, p); err != nil {
			return p.Phase, err
		}
		// Check policy before fencing. Pending policy writes are quiesced by
		// stopping the old process and its last policy is read again below.
		if _, _, err := w.current(ctx); err != nil {
			return p.Phase, waitReason("original broker policy acknowledgement unavailable")
		}
		// The old reconciler supersedes staged plans under the same lease.
		// Fence only the exact plan that is still staged.
		lock, err := policy.LockFile(w.root, transitionLock)
		if err != nil {
			return p.Phase, errUpgrade
		}
		defer func() { _ = lock.Close() }()
		current, err := ReadPlan(w.root)
		if err != nil || current.Phase != staged || current.Commit != p.Commit || current.To != p.To {
			return p.Phase, errUpgrade
		}
		if w.legacyControl || (p.Cluster && w.controlMember != uuid.Nil) {
			p.ControlCutover, err = w.prepareControlCutover(ctx, p)
			if err != nil {
				return p.Phase, err
			}
		}
		return save(fenced)
	case fenced:
		for i, r := range p.roles() {
			if i == 1 && p.ControlRevision == nil {
				ack, session, err := w.current(ctx)
				if err != nil {
					return p.Phase, errUpgrade
				}
				p.ControlRevision = &ack.Revision
				p.ControlSession = &session
				if err := writePlan(w.root, p); err != nil {
					return p.Phase, err
				}
			}
			live, _, err := readRole(ctx, w.Writer, p, r)
			if err != nil {
				return p.Phase, err
			}
			if err := power(ctx, w.Writer, live, api.Stopped, "stop"); err != nil {
				return p.Phase, err
			}
		}
		if p.ControlCutover != nil {
			if err := w.publishCutoverPin(ctx, p); err != nil {
				return p.Phase, err
			}
		}
		p.BrokerStopped = time.Now().UTC()
		return save(broker)
	case broker:
		// The old process might have been started by Incus during recovery.
		// The durable fence prevents it from reopening the journal.
		reconciler, _, err := readRole(ctx, w.Writer, p, p.roles()[0])
		if err != nil {
			return p.Phase, err
		}
		if err := power(ctx, w.Writer, reconciler, api.Stopped, "stop"); err != nil {
			return p.Phase, err
		}
		live, err := w.replaceRoot(ctx, p, p.roles()[1])
		if err != nil {
			return p.Phase, err
		}
		if err := power(ctx, w.Writer, live, api.Running, "start"); err != nil {
			return p.Phase, err
		}
		if !w.acknowledged(ctx, p) {
			return p.Phase, errUpgrade
		}
		if _, err := w.replaceRoot(ctx, p, p.roles()[0]); err != nil {
			return p.Phase, err
		}
		if err := policy.WriteFile(w.root, bootstrap.HandoffFile, marker(p, p.To), 0600); err != nil {
			return p.Phase, err
		}
		return save(released)
	case released:
		b, _, err := readRole(ctx, w.Writer, p, p.roles()[1])
		if err != nil || b.Config[incusapi.BootstrapIdentityKey] != p.To {
			return p.Phase, errUpgrade
		}
		if err := power(ctx, w.Writer, b, api.Running, "start"); err != nil || (p.ControlCutover == nil && !w.acknowledged(ctx, p)) {
			return p.Phase, errUpgrade
		}
		r, _, err := readRole(ctx, w.Writer, p, p.roles()[0])
		if err != nil || r.Config[incusapi.BootstrapIdentityKey] != p.To {
			return p.Phase, errUpgrade
		}
		if r.StatusCode != api.Running {
			return p.Phase, power(ctx, w.Writer, r, api.Running, "start")
		}
		if !online(w.root, p) {
			return p.Phase, errUpgrade
		}
		phase, err := save(complete)
		if err == nil && p.ControlCutover != nil {
			_ = w.root.Remove(workerControlKey)
		}
		return phase, err
	default:
		return p.Phase, errUpgrade
	}
}

func (w upgradeWorker) replaceRoot(ctx context.Context, p Plan, r role) (*api.Instance, error) {
	live, etag, err := readRole(ctx, w.Writer, p, r)
	if err != nil {
		return nil, err
	}
	if live.Config["volatile.base_image"] != p.ToImage || live.Config[incusapi.BootstrapIdentityKey] != p.To {
		if live.StatusCode != api.Stopped || verifyVolumes(ctx, w.Writer, p, live) != nil {
			return nil, errUpgrade
		}
		if live.Config["volatile.base_image"] != p.ToImage {
			id, err := w.Writer.RebuildInstance(ctx, r.name, p.ToImage, p.Architecture)
			if err := wait(ctx, w.Writer, id, err); err != nil {
				return nil, err
			}
			live, etag, err = readRole(ctx, w.Writer, p, r)
			if err != nil || live.Config["volatile.base_image"] != p.ToImage {
				return nil, errUpgrade
			}
		}
		config := live.Writable()
		config.Config[incusapi.BootstrapIdentityKey] = p.To
		argv, err := roleArgs(live, r.mode)
		if err != nil {
			return nil, err
		}
		if change, ok := p.Settings[r.name]; ok {
			config.Devices, argv, err = applySettings(config.Config, config.Devices, argv, change.To, change.From)
			if err != nil {
				return nil, err
			}
		}
		cluster, err := desiredCluster(p)
		if err != nil {
			return nil, err
		}
		if r.mode == "reconcile" {
			argv, err = replaceArg(argv, "-management-identity", p.From, p.To)
			if err != nil {
				return nil, err
			}
			// Stage the enrollment again before the reconciler can read
			// it; the members already carry their markers.
			if argv, err = switchToCluster(argv, cluster); err != nil {
				return nil, err
			}
			// A plan that keeps the declaration keeps the staged config.
			if cluster != nil && p.Cluster {
				if err := w.stageClusterConfig(ctx, cluster); err != nil {
					return nil, err
				}
			}
		}
		// The reconciler mounts the fixed credentials layout and the broker
		// none of it. The broker otherwise keeps its original startup marker:
		// its epoch and high-water state remain read by the same arguments on
		// the original volume.
		set, err := snapshotSet(p)
		if err != nil {
			return nil, err
		}
		argv, config.Devices, err = migrateCredentials(r.mode, argv, config.Devices, set)
		if err != nil {
			return nil, err
		}
		argv, config.Devices, err = switchBrokerControl(argv, config.Devices, p, r.mode, false)
		if err != nil {
			return nil, err
		}
		config.Config["oci.entrypoint"] = shellquote.Join(argv...)
		target := *live
		target.Devices = config.Devices
		if verifyVolumes(ctx, w.Writer, p, &target) != nil {
			return nil, errUpgrade
		}
		if err := mountTargets(ctx, w.Writer, &target); err != nil {
			return nil, err
		}
		id, err := w.Writer.UpdateInstance(ctx, r.name, etag, config)
		if err := wait(ctx, w.Writer, id, err); err != nil {
			return nil, err
		}
		live, _, err = readRole(ctx, w.Writer, p, r)
		if err != nil || live.Config[incusapi.BootstrapIdentityKey] != p.To || !settingsApplied(live, p, r) ||
			!credentialsMigrated(live, r.mode, set) || (r.mode == "reconcile" && !clusterSwitched(live, cluster)) {
			return nil, errUpgrade
		}
	}
	return live, nil
}

// settingsApplied verifies the role's handoff settings after the update.
func settingsApplied(live *api.Instance, p Plan, r role) bool {
	change, ok := p.Settings[r.name]
	if !ok {
		return true
	}
	for key := range change.From.Config {
		if _, kept := change.To.Config[key]; !kept && live.Config[key] != "" {
			return false
		}
	}
	for key, value := range change.To.Config {
		if live.Config[key] != value {
			return false
		}
	}
	if change.To.Network != "" && live.Devices[roleNIC]["network"] != change.To.Network {
		return false
	}
	return metricsApplied(live, r.mode, change.To.MetricsConsumer)
}

// metricsApplied verifies the metrics consumer of a role: the switch and the
// device of the consumer's mount are exactly those of the consumer, and no
// other device is mounted there.
func metricsApplied(live *api.Instance, mode, consumer string) bool {
	argv, err := roleArgs(live, mode)
	if err != nil || slices.Contains(argv, managementplan.MetricsFlag) != (consumer != "") {
		return false
	}
	want, err := withMetrics(live.Devices, consumer)
	return err == nil && maps.EqualFunc(want, live.Devices, maps.Equal[map[string]string])
}

// checkNetworks proves before fencing that each new role network exists and
// is usable from the project. A failed native update after both roles have
// stopped would otherwise leave the installation without a writer.
func (c Coordinator) checkNetworks(ctx context.Context, p Plan) error {
	if len(p.Settings) == 0 {
		return nil
	}
	for _, change := range p.Settings {
		if change.To.Network == "" || change.To.Network == change.From.Network {
			continue
		}
		if !c.Writer.NetworkUsable(ctx, change.To.Network) {
			return fmt.Errorf("%w: role network %s is not usable", errUpgrade, change.To.Network)
		}
	}
	return nil
}

func marker(p Plan, identity string) []byte {
	return []byte(p.Bootstrap + "\n" + identity + "\n")
}

func validBootstrapMarker(root *os.Root, p Plan, identity string) bool {
	raw, err := policy.ReadFile(root, bootstrap.HandoffFile, 128)
	return err == nil && string(raw) == string(marker(p, identity))
}

func (w upgradeWorker) current(ctx context.Context) (policy.Ack, uuid.UUID, error) {
	status, err := w.rpc.GetStatus(ctx)
	if err != nil {
		return policy.Ack{}, uuid.Nil, err
	}
	return brokercontrol.Current(status, w.epoch, time.Now(), 20*time.Second)
}

func (w upgradeWorker) acknowledged(ctx context.Context, p Plan) bool {
	if p.ControlRevision == nil || p.ControlSession == nil {
		return false
	}
	if p.ControlCutover != nil {
		client, err := w.cutoverClient(ctx, p)
		if err != nil {
			return false
		}
		defer client.Close()
		w.rpc = client
	}
	ack, session, err := w.current(ctx)
	if err != nil || session == *p.ControlSession || !ack.RefreshedAt.After(p.BrokerStopped) {
		return false
	}
	if ack.Revision == *p.ControlRevision {
		return true
	}
	// Only the released successor can advance the policy beyond the fence.
	return p.Phase == released && ack.Epoch == p.ControlRevision.Epoch && ack.Generation > p.ControlRevision.Generation
}

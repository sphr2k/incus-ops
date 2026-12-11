package observer

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/lxc/incus/v7/shared/api"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

const (
	defaultResync = 5 * time.Minute
	defaultQueue  = 256
)

var (
	errDirtyOverflow = errors.New("pending Incus invalidations exceeded capacity")
	errStreamClosed  = errors.New("lifecycle stream closed")
)

type Options struct {
	Pools                  []string
	ResyncInterval         time.Duration
	NetworkRefreshInterval time.Duration
	EventBuffer            int
	Metrics                *telemetry.Reconcile
}

// Controller is the exclusive COSI writer of live Incus observations. An
// instance observes one project on a standalone Incus daemon.
type Controller struct {
	client         *incusapi.Client
	project        string
	scopes         []inventoryScope
	byScope        map[Scope]inventoryScope
	resync         time.Duration
	networkRefresh time.Duration
	queueSize      int
	retryMin       time.Duration
	retryMax       time.Duration
	metrics        *telemetry.Reconcile
	// cause is the error behind the last failure reason, for the log only.
	cause error
}

var _ controller.Controller = (*Controller)(nil)

func New(client *incusapi.Client, options Options) (*Controller, error) {
	if client.Clustered() && !client.MemberScoped() {
		return nil, errors.New("observer requires a standalone Incus server or an explicit cluster member")
	}
	project := client.Project()
	if !validSegment(project) || options.NetworkRefreshInterval < 0 || options.ResyncInterval < 0 || options.EventBuffer < 0 {
		return nil, errors.New("invalid Incus observer options")
	}
	c := &Controller{
		client: client, project: project, resync: options.ResyncInterval, queueSize: options.EventBuffer, metrics: options.Metrics,
		retryMin: 500 * time.Millisecond, retryMax: 30 * time.Second,
		byScope: make(map[Scope]inventoryScope),
	}
	if c.resync == 0 {
		c.resync = defaultResync
	}
	c.networkRefresh = options.NetworkRefreshInterval
	if c.networkRefresh == 0 {
		c.networkRefresh = defaultNetworkRefresh
	}
	if c.queueSize == 0 {
		c.queueSize = defaultQueue
	}

	c.scopes = []inventoryScope{
		newScope(Scope{Project: project, Kind: InstanceType, Pool: ""}, "", client.ListInstances, client.GetInstance,
			func(i api.Instance) string { return i.Name }, instanceItem),
		newScope(Scope{Project: project, Kind: ProfileType, Pool: ""}, "features.profiles", client.ListProfiles, client.GetProfile,
			func(p api.Profile) string { return p.Name }, profileItem),
		newScope(Scope{Project: project, Kind: NetworkType, Pool: ""}, "features.networks", c.listNetworks, client.GetNetwork,
			func(n api.Network) string { return n.Name }, networkItem),
	}
	pools := slices.Clone(options.Pools)
	slices.Sort(pools)
	for _, pool := range slices.Compact(pools) {
		if !validSegment(pool) {
			return nil, errors.New("invalid Incus storage pool name")
		}
		c.scopes = append(c.scopes, newScope(Scope{Project: project, Kind: VolumeType, Pool: pool}, "features.storage.volumes",
			func(ctx context.Context) ([]api.StorageVolume, error) {
				return client.ListCustomVolumes(ctx, pool)
			},
			func(ctx context.Context, name string) (*api.StorageVolume, string, error) {
				return client.GetCustomVolume(ctx, pool, name)
			},
			func(v api.StorageVolume) string { return v.Name }, volumeItem))
	}
	for _, scope := range c.scopes {
		c.byScope[scope.Scope] = scope
	}
	return c, nil
}

func (c *Controller) Name() string { return "IncusObserverController" }

func (c *Controller) Inputs() []controller.Input { return nil }

func (c *Controller) Outputs() []controller.Output {
	return []controller.Output{
		{Type: InstanceType, Kind: controller.OutputExclusive},
		{Type: VolumeType, Kind: controller.OutputExclusive},
		{Type: ProfileType, Kind: controller.OutputExclusive},
		{Type: NetworkType, Kind: controller.OutputExclusive},
		{Type: CoverageType, Kind: controller.OutputExclusive},
	}
}

func (c *Controller) Run(ctx context.Context, rt controller.Runtime, logger *zap.Logger) error {
	coverage := make(map[Scope]CoverageSpec, len(c.scopes))
	for _, scope := range c.scopes {
		coverage[scope.Scope] = CoverageSpec{Scope: scope.Scope}
	}
	if err := setCoverage(ctx, rt, coverage, nil, false, "connecting"); err != nil {
		return err
	}

	delay := c.retryMin
	for ctx.Err() == nil {
		ready, failure := c.observe(ctx, rt, coverage)
		if ctx.Err() != nil {
			return nil
		}
		for scope, report := range coverage {
			report.Failures++
			if failure == "overflow" {
				report.Overflows++
			}
			coverage[scope] = report
		}
		if err := setCoverage(ctx, rt, coverage, nil, false, failure); err != nil {
			return err
		}
		// The coverage carries only a reason code. Without the cause an
		// operator cannot tell which native read or stream failed.
		logger.Warn("Incus observer will resync", zap.String("reason", failure), zap.Error(c.cause))
		if ready {
			delay = c.retryMin
			rt.ResetRestartBackoff()
		}
		// Jitter between half and all of the current exponential backoff.
		timer := time.NewTimer(delay/2 + rand.N(delay/2))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		delay = min(c.retryMax, delay*2)
	}
	return nil
}

func (c *Controller) observe(ctx context.Context, rt controller.Runtime, coverage map[Scope]CoverageSpec) (bool, string) {
	readCtx, cancel := context.WithCancel(ctx)
	stream, err := c.client.Subscribe(readCtx, c.queueSize)
	if err != nil {
		cancel()
		c.cause = err
		return false, "subscribe_failed"
	}
	c.metrics.ObserverConnected(true)
	defer c.metrics.ObserverConnected(false)
	go func() {
		select {
		case <-stream.Done():
			cancel()
		case <-readCtx.Done():
		}
	}()
	defer func() {
		cancel()
		_ = stream.Wait()
	}()

	ticker := time.NewTicker(c.resync)
	defer ticker.Stop()
	networks := newNetworkRefresh(readCtx, c, rt)
	defer networks.close()
	ready := false
	full := true
	for readCtx.Err() == nil {
		if full {
			networks.invalidateWorker()
			clear(networks.fresh)
			err := c.resyncInventory(readCtx, rt, coverage, stream)
			c.metrics.ObserverResync(err == nil)
			if err != nil {
				return ready, c.failed(stream, err)
			}
			ready = true
			full = false
			networks.due = true
		}
		networks.startIfDue()
		// Prefer a due full resync over a continually busy event queue.
		select {
		case <-ticker.C:
			full = true
			continue
		default:
		}
		select {
		case <-readCtx.Done():
			return ready, c.failed(stream, readCtx.Err())
		case <-ticker.C:
			full = true
		case <-networks.ticker.C:
			if err := networks.tick(); err != nil {
				return ready, c.failed(stream, err)
			}
		case result, open := <-networks.results:
			if err := networks.receive(result, open, stream); err != nil {
				return ready, c.failed(stream, err)
			}
		case event, open := <-stream.Events:
			if !open {
				return ready, c.failed(stream, errStreamClosed)
			}
			dirty := invalidations{keys: make(map[Key]struct{})}
			if err := c.addEvent(&dirty, event); err != nil {
				return ready, c.failed(stream, err)
			}
			if err := c.drain(stream.Events, &dirty); err != nil {
				return ready, c.failed(stream, err)
			}
			full = dirty.full
			if !full {
				if err := networks.invalidate(dirty); err != nil {
					return ready, c.failed(stream, err)
				}
			}
			if !full && len(dirty.keys) != 0 {
				eligible := make(map[Scope]bool, len(coverage))
				for scope, report := range coverage {
					eligible[scope] = report.Complete
				}
				if err := c.refresh(readCtx, rt, dirty.keys, eligible); err != nil {
					return ready, c.failed(stream, err)
				}
			}
		}
	}
	return ready, c.failed(stream, readCtx.Err())
}

func (c *Controller) resyncInventory(ctx context.Context, rt controller.Runtime, coverage map[Scope]CoverageSpec, stream *incusapi.Subscription) error {
	if err := setCoverage(ctx, rt, coverage, nil, true, "resyncing"); err != nil {
		return err
	}

	var eligible map[Scope]bool
	dirty := invalidations{full: true}
	for batches := 0; batches <= c.queueSize; batches++ {
		if dirty.full {
			var err error
			eligible, err = c.scopedInventory(ctx)
			if err != nil {
				return err
			}
			if err := c.fullInventory(ctx, rt, eligible); err != nil {
				return err
			}
		} else if err := c.refresh(ctx, rt, dirty.keys, eligible); err != nil {
			return err
		}
		// Apply invalidations buffered during native reads before granting
		// coverage. A continuous flood leaves coverage unknown.
		dirty = invalidations{keys: make(map[Key]struct{})}
		if err := c.drain(stream.Events, &dirty); err != nil {
			return err
		}
		if !dirty.full && len(dirty.keys) == 0 {
			return setCoverage(ctx, rt, coverage, eligible, true, "")
		}
	}
	return errDirtyOverflow
}

func (c *Controller) scopedInventory(ctx context.Context) (map[Scope]bool, error) {
	var features api.ConfigMap
	if c.project != api.ProjectDefaultName {
		project, err := c.client.GetProject(ctx)
		if err != nil {
			return nil, err
		}
		if project == nil || project.Name != c.project {
			return nil, errInvalidInventory
		}
		features = project.Config
	}
	eligible := make(map[Scope]bool, len(c.scopes))
	for _, scope := range c.scopes {
		eligible[scope.Scope] = c.project == api.ProjectDefaultName || scope.feature == "" || features[scope.feature] == "true"
		if scope.Kind == NetworkType && c.project != api.ProjectDefaultName && features["restricted.networks.access"] != "" {
			// Incus can include networks shared from default in the list,
			// while their lifecycle events remain in the default project.
			eligible[scope.Scope] = false
		}
	}
	return eligible, nil
}

func (c *Controller) drain(events <-chan api.Event, dirty *invalidations) error {
	// Limit the batch to the current buffer and a single concurrent arrival.
	for range min(len(events)+1, c.queueSize) {
		select {
		case event, open := <-events:
			if !open {
				return errStreamClosed
			}
			if err := c.addEvent(dirty, event); err != nil {
				return err
			}
		default:
			return nil
		}
	}
	return nil
}

func setCoverage(ctx context.Context, rt controller.Runtime, coverage map[Scope]CoverageSpec, complete map[Scope]bool, connected bool, reason string) error {
	for scope, report := range coverage {
		report.Connected = connected
		report.Complete = complete[scope]
		report.Reason = reason
		if report.Complete {
			report.LastSuccess = time.Now().UTC()
			report.Resyncs++
		} else if reason == "" {
			report.Reason = "inherited_scope"
		}
		if err := publish(ctx, rt, NewCoverage(report)); err != nil {
			return err
		}
		coverage[scope] = report
	}
	return nil
}

func (c *Controller) failed(stream *incusapi.Subscription, err error) string {
	c.cause = err
	return failureReason(stream, err)
}

func failureReason(stream *incusapi.Subscription, err error) string {
	if errors.Is(err, errDirtyOverflow) {
		return "overflow"
	}
	if errors.Is(err, errStreamClosed) {
		return streamEndReason(stream.Wait())
	}
	select {
	case <-stream.Done():
		return streamEndReason(stream.Wait())
	default:
		return "read_failed"
	}
}

func streamEndReason(err error) string {
	if errors.Is(err, incusapi.ErrEventOverflow) {
		return "overflow"
	}
	return "disconnected"
}

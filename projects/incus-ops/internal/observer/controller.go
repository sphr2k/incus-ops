package observer

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

const (
	defaultResync = 5 * time.Minute
	defaultQueue  = 256
	// defaultMemberRetry rereads a held member scope. The endpoint answers
	// the project-wide list, so a retry does not wait on the member.
	defaultMemberRetry = 15 * time.Second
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
// instance observes one project on a standalone Incus daemon, on one cluster
// member, or on every enrolled member of a cluster.
type Controller struct {
	client  *incusapi.Client
	project string
	// members maps each enrolled member name, as Incus reports it in a
	// location, to the enrollment ID that keys its scopes. It is nil outside
	// cluster mode.
	members map[string]string
	scopes  []inventoryScope
	lists   []inventoryList
	byScope map[Scope]inventoryScope
	// kinds holds the observed scopes without their member.
	kinds map[Scope]bool
	// memberLists finds the list of a member kind by its scope without member.
	memberLists map[Scope]int
	// memberRetry is how often held member scopes are reread.
	memberRetry    time.Duration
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
	c, pools, err := newController(client, options)
	if err != nil {
		return nil, err
	}
	project := c.project
	addScope(c, Scope{Project: project, Kind: InstanceType}, "", client.ListInstances, client.GetInstance,
		instanceName, instanceItem)
	c.addProjectScopes()
	for _, pool := range pools {
		addScope(c, Scope{Project: project, Kind: VolumeType, Pool: pool}, "features.storage.volumes",
			func(ctx context.Context) ([]api.StorageVolume, error) {
				return client.ListCustomVolumes(ctx, pool)
			},
			func(ctx context.Context, name string) (*api.StorageVolume, string, error) {
				return client.GetCustomVolume(ctx, pool, name)
			},
			volumeName, volumeItem)
	}
	c.index()
	return c, nil
}

// NewCluster observes one project on every enrolled member of a cluster.
// Each kind is listed once through the pinned endpoint, and instances and
// custom volumes are attributed to members by location. Coverage is per
// (member, kind, pool), so an offline member holds back only its own scopes.
// Profiles and networks are project-wide. Events are attributed by their
// location; an event without one rereads the whole inventory.
func NewCluster(cluster *incusapi.Cluster, options Options) (*Controller, error) {
	client := cluster.Endpoint()
	if !client.Clustered() || client.MemberScoped() {
		return nil, errors.New("cluster observer requires the unscoped cluster endpoint")
	}
	c, pools, err := newController(client, options)
	if err != nil {
		return nil, err
	}
	enrolled := cluster.Enrollments()
	c.members = make(map[string]string, len(enrolled))
	for _, member := range enrolled {
		if !validSegment(member.Name) || member.ID == uuid.Nil {
			return nil, errors.New("cluster observer requires enrolled members")
		}
		c.members[member.Name] = member.ID.String()
	}
	if len(c.members) == 0 || len(c.members) != len(enrolled) {
		return nil, errors.New("cluster observer requires enrolled members")
	}
	project := c.project
	// Scopes are keyed by the member name Incus reports as location.
	scopes := func(kind resource.Type, pool string) map[string]Scope {
		byLocation := make(map[string]Scope, len(c.members))
		for name, id := range c.members {
			byLocation[name] = Scope{Project: project, Kind: kind, Pool: pool, Member: id}
		}
		return byLocation
	}
	addMemberScopes(c, scopes(InstanceType, ""), "", true, client.ListInstances,
		instanceName, func(i api.Instance) string { return i.Location }, instanceItem)
	c.addProjectScopes()
	for _, pool := range pools {
		addMemberScopes(c, scopes(VolumeType, pool), "features.storage.volumes", false,
			func(ctx context.Context) ([]api.StorageVolume, error) {
				return client.ListCustomVolumes(ctx, pool)
			},
			volumeName, func(v api.StorageVolume) string { return v.Location }, volumeItem)
	}
	c.index()
	return c, nil
}

func instanceName(i api.Instance) string    { return i.Name }
func volumeName(v api.StorageVolume) string { return v.Name }

// addProjectScopes observes the kinds that are project-wide in a cluster.
func (c *Controller) addProjectScopes() {
	client := c.client
	addScope(c, Scope{Project: c.project, Kind: ProfileType}, "features.profiles", client.ListProfiles, client.GetProfile,
		func(p api.Profile) string { return p.Name }, profileItem)
	addScope(c, Scope{Project: c.project, Kind: NetworkType}, "features.networks", c.listNetworks, client.GetNetwork,
		func(n api.Network) string { return n.Name }, networkItem)
}

func (c *Controller) index() {
	for _, scope := range c.scopes {
		c.byScope[scope.Scope] = scope
		kind := scope.Scope
		kind.Member = ""
		c.kinds[kind] = true
	}
}

// newController validates the options and returns the sorted pools.
func newController(client *incusapi.Client, options Options) (*Controller, []string, error) {
	project := client.Project()
	if !validSegment(project) || options.NetworkRefreshInterval < 0 || options.ResyncInterval < 0 || options.EventBuffer < 0 {
		return nil, nil, errors.New("invalid Incus observer options")
	}
	c := &Controller{
		client: client, project: project, resync: options.ResyncInterval, queueSize: options.EventBuffer, metrics: options.Metrics,
		retryMin: 500 * time.Millisecond, retryMax: 30 * time.Second,
		byScope: make(map[Scope]inventoryScope), kinds: make(map[Scope]bool), memberLists: make(map[Scope]int),
		memberRetry: defaultMemberRetry,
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
	pools := slices.Clone(options.Pools)
	slices.Sort(pools)
	pools = slices.Compact(pools)
	for _, pool := range pools {
		if !validSegment(pool) {
			return nil, nil, errors.New("invalid Incus storage pool name")
		}
	}
	return c, pools, nil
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
	if err := setCoverage(ctx, rt, coverage, nil, false, "connecting", nil); err != nil {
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
		if err := setCoverage(ctx, rt, coverage, nil, false, failure, nil); err != nil {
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
	retry := time.NewTicker(c.memberRetry)
	defer retry.Stop()
	networks := newNetworkRefresh(readCtx, c, rt)
	defer networks.close()
	// held are the member scopes whose own inventory failed while the
	// others kept coverage. They are reread until they recover.
	held := make(map[Scope]error)
	ready := false
	full := true
	for readCtx.Err() == nil {
		if full {
			networks.invalidateWorker()
			clear(networks.fresh)
			err := c.resyncInventory(readCtx, rt, coverage, stream, held)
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
		case <-retry.C:
			if len(held) == 0 {
				continue
			}
			dirty := invalidations{lists: c.listsHolding(held)}
			if err := c.updateCoverage(readCtx, rt, coverage, dirty, held); err != nil {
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
			if !full && !dirty.empty() {
				if err := c.updateCoverage(readCtx, rt, coverage, dirty, held); err != nil {
					return ready, c.failed(stream, err)
				}
			}
		}
	}
	return ready, c.failed(stream, readCtx.Err())
}

// updateCoverage applies targeted invalidations on top of the current
// coverage and publishes the scopes whose authority changed. A member scope
// that fails is held without touching the others.
func (c *Controller) updateCoverage(ctx context.Context, rt controller.Runtime, coverage map[Scope]CoverageSpec, dirty invalidations, held map[Scope]error) error {
	eligible := make(map[Scope]bool, len(coverage))
	for scope, report := range coverage {
		eligible[scope] = report.Complete
	}
	if err := c.update(ctx, rt, dirty, eligible, held); err != nil {
		return err
	}
	for scope, report := range coverage {
		complete, reason := eligible[scope], report.Reason
		if complete {
			reason = ""
		} else if held := heldReason(held[scope]); held != "" {
			reason = held
		}
		if complete == report.Complete && reason == report.Reason {
			continue
		}
		report.Complete, report.Reason = complete, reason
		if complete {
			report.LastSuccess = time.Now().UTC()
			report.Resyncs++
		}
		if err := publish(ctx, rt, NewCoverage(report)); err != nil {
			return err
		}
		coverage[scope] = report
	}
	return nil
}

// listsHolding returns the lists that cover a held scope.
func (c *Controller) listsHolding(held map[Scope]error) map[int]struct{} {
	lists := make(map[int]struct{})
	for i, list := range c.lists {
		if slices.ContainsFunc(list.scopes, func(scope Scope) bool { return held[scope] != nil }) {
			lists[i] = struct{}{}
		}
	}
	return lists
}

func (c *Controller) resyncInventory(ctx context.Context, rt controller.Runtime, coverage map[Scope]CoverageSpec, stream *incusapi.Subscription, held map[Scope]error) error {
	if err := setCoverage(ctx, rt, coverage, nil, true, "resyncing", nil); err != nil {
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
			clear(held)
			if err := c.fullInventory(ctx, rt, eligible, held); err != nil {
				return err
			}
		} else if err := c.update(ctx, rt, dirty, eligible, held); err != nil {
			return err
		}
		// Apply invalidations buffered during native reads before granting
		// coverage. A continuous flood leaves coverage unknown.
		dirty = invalidations{keys: make(map[Key]struct{})}
		if err := c.drain(stream.Events, &dirty); err != nil {
			return err
		}
		if !dirty.full && dirty.empty() {
			return setCoverage(ctx, rt, coverage, eligible, true, "", held)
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

// setCoverage publishes every scope's report. held names the member scopes
// whose own inventory failed while the rest of the read succeeded.
// coverageReason is the reason a coverage report carries next. Only a
// complete scope is resyncing: one that was held or incomplete keeps its
// cause until the resync completes it.
func coverageReason(reason string, wasComplete bool, previous string) string {
	if reason == "resyncing" && !wasComplete && previous != "" {
		return previous
	}
	return reason
}

func setCoverage(ctx context.Context, rt controller.Runtime, coverage map[Scope]CoverageSpec, complete map[Scope]bool, connected bool, reason string, held map[Scope]error) error {
	for scope, report := range coverage {
		wasComplete, previous := report.Complete, report.Reason
		report.Connected = connected
		report.Complete = complete[scope]
		report.Reason = coverageReason(reason, wasComplete, previous)
		switch {
		case report.Complete:
			report.LastSuccess = time.Now().UTC()
			report.Resyncs++
		case reason != "":
		case held[scope] != nil:
			report.Reason = heldReason(held[scope])
		default:
			report.Reason = "inherited_scope"
		}
		if err := publish(ctx, rt, NewCoverage(report)); err != nil {
			return err
		}
		coverage[scope] = report
	}
	return nil
}

// heldReason names why a member scope is held, or is empty if it is not.
func heldReason(cause error) string {
	switch {
	case cause == nil:
		return ""
	case errors.Is(cause, errUnknownLocation):
		return "unknown_location"
	default:
		return "member_incomplete"
	}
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

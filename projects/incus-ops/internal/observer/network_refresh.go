package observer

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/sphr2k/incus-ops/internal/incusapi"
)

const (
	defaultNetworkRefresh = time.Minute
	networkRequestTimeout = 5 * time.Second
)

type networkResult struct {
	key     Key
	digest  [32]byte
	network NetworkObservation
	readAt  time.Time
	failed  bool
}

// readNetworks uses a single worker and a cancellable, unbuffered handoff.
// Neither native runtime-state requests nor a slow response blocks inventory.
func (c *Controller) readNetworks(ctx context.Context, results chan<- networkResult) {
	defer close(results)
	lookup, err := c.networkProjectLookup(ctx)
	if err != nil {
		sendNetworkFailure(ctx, results)
		return
	}
	// In cluster mode this is one project-wide list through the endpoint,
	// which the database leader answers locally, well within the timeout.
	// Each state read below is forwarded to the instance's member and has
	// its own timeout, so a slow member only loses its own addresses.
	request, cancel := context.WithTimeout(ctx, networkRequestTimeout)
	instances, err := c.client.ListInstances(request)
	cancel()
	if err != nil || instances == nil {
		sendNetworkFailure(ctx, results)
		return
	}

	for _, instance := range instances {
		if ctx.Err() != nil {
			return
		}
		key, attributed := c.instanceKey(instance)
		if instance.StatusCode != api.Running || !attributed || !inProject(key, instance.Project) || !validSegment(instance.Name) {
			continue
		}
		digest, err := InstanceDigest(instance)
		if err != nil {
			continue
		}
		started := time.Now()
		request, cancel := context.WithTimeout(ctx, networkRequestTimeout)
		live, err := c.client.GetInstanceState(request, instance.Name)
		cancel()
		if err != nil {
			live = nil
		}
		result := networkResult{
			key: key, digest: digest,
			network: projectNetwork(instance, live, lookup), readAt: started,
		}
		select {
		case results <- result:
		case <-ctx.Done():
			return
		}
	}
}

// instanceKey returns the observation key of a listed instance. A cluster
// observer attributes it to its member; an unenrolled one has no key.
func (c *Controller) instanceKey(instance api.Instance) (Key, bool) {
	scope := Scope{Project: c.project, Kind: InstanceType}
	if c.members != nil {
		id, enrolled := c.members[instance.Location]
		if !enrolled {
			return Key{}, false
		}
		scope.Member = id
	}
	return Key{scope, instance.Name}, true
}

func sendNetworkFailure(ctx context.Context, results chan<- networkResult) {
	select {
	case results <- networkResult{failed: true}:
	case <-ctx.Done():
	}
}

func (c *Controller) networkProjectLookup(ctx context.Context) (func(string) string, error) {
	if c.project == api.ProjectDefaultName {
		return func(string) string { return api.ProjectDefaultName }, nil
	}
	request, cancel := context.WithTimeout(ctx, networkRequestTimeout)
	defer cancel()
	project, err := c.client.GetProject(request)
	if err != nil {
		return nil, err
	}
	if project == nil || project.Name != c.project {
		return nil, errInvalidInventory
	}
	local := util.IsTrue(project.Config["features.networks"])
	restricted := util.IsTrue(project.Config["restricted"])
	shared := strings.Split(project.Config["restricted.networks.access"], ",")
	return func(name string) string {
		if !local || (restricted && slices.ContainsFunc(shared, func(s string) bool { return strings.TrimSpace(s) == name })) {
			return api.ProjectDefaultName
		}
		return c.project
	}, nil
}

func setInstanceNetwork(ctx context.Context, rt controller.Runtime, key Key, digest *[32]byte, network NetworkObservation) (bool, error) {
	res, err := rt.GetUncached(ctx, key.Pointer())
	if state.IsNotFoundError(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	instance := res.(*ObservedInstance)
	spec := instance.TypedSpec()
	if spec.Power != api.Running || (digest != nil && *digest != spec.Digest) {
		return false, nil
	}
	if resource.Equal(instance, typedInstanceWithNetwork(instance, network)) {
		return true, nil
	}
	spec.Network = network
	return true, publish(ctx, rt, instance)
}

func typedInstanceWithNetwork(instance *ObservedInstance, network NetworkObservation) *ObservedInstance {
	copy := instance.DeepCopy().(*ObservedInstance)
	copy.TypedSpec().Network = network
	return copy
}

type networkRefresh struct {
	ctx      context.Context
	observer *Controller
	runtime  controller.Runtime
	ticker   *time.Ticker
	results  <-chan networkResult
	cancel   context.CancelFunc
	due      bool
	next     time.Time
	fresh    map[Key]time.Time
}

func newNetworkRefresh(ctx context.Context, observer *Controller, rt controller.Runtime) *networkRefresh {
	return &networkRefresh{
		ctx: ctx, observer: observer, runtime: rt,
		ticker: time.NewTicker(max(time.Nanosecond, observer.networkRefresh/4)),
		fresh:  make(map[Key]time.Time),
	}
}

func (n *networkRefresh) close() {
	n.ticker.Stop()
	n.invalidateWorker()
	// The requests are context-bound and this drains the worker before a new
	// subscription can start another one.
	if n.results != nil {
		for range n.results {
		}
	}
}

func (n *networkRefresh) startIfDue() {
	if !n.due || n.results != nil {
		return
	}
	ctx, cancel := context.WithCancel(n.ctx)
	results := make(chan networkResult)
	n.cancel, n.results, n.due = cancel, results, false
	n.next = time.Now().Add(n.observer.networkRefresh)
	go n.observer.readNetworks(ctx, results)
}

func (n *networkRefresh) invalidateWorker() {
	if n.cancel != nil {
		n.cancel()
		n.cancel = nil
	}
}

func (n *networkRefresh) tick() error {
	now := time.Now()
	if !now.Before(n.next) {
		n.due = true
	}
	// Schedule removal a quarter-interval early so tick granularity does
	// not extend the two-interval freshness window.
	maxAge := n.observer.networkRefresh + n.observer.networkRefresh*3/4
	for key, timestamp := range n.fresh {
		if now.Sub(timestamp) < maxAge {
			continue
		}
		if _, err := setInstanceNetwork(n.ctx, n.runtime, key, nil, NetworkObservation{}); err != nil {
			return err
		}
		delete(n.fresh, key)
	}
	return nil
}

func (n *networkRefresh) invalidate(dirty invalidations) error {
	stale, all, changed := staleNetworks(dirty, n.fresh, func(list int) bool {
		return n.observer.lists[list].scopes[0].Kind == InstanceType
	})
	for _, key := range stale {
		if err := n.invalidateKey(key); err != nil {
			return err
		}
	}
	if all || changed {
		n.invalidateWorker()
		n.due = true
	}
	return nil
}

// staleNetworks selects the instance network observations a batch of
// invalidations makes stale. A reread instance list stales every network,
// unless all of its events named their instance: instance names are
// project-wide, so only those instances' networks are stale.
func staleNetworks(dirty invalidations, fresh map[Key]time.Time, instanceList func(int) bool) (stale []Key, all, changed bool) {
	for list := range dirty.lists {
		if !instanceList(list) {
			continue
		}
		if dirty.anonymous || len(dirty.names) == 0 {
			all = true
		} else {
			// A named instance may have no network observation yet: a new
			// or started instance still needs a refresh.
			changed = true
		}
	}
	for key := range dirty.keys {
		switch key.Kind {
		case ProfileType, NetworkType:
			all = true
		case InstanceType:
			changed = true
			stale = append(stale, key)
		}
	}
	if all {
		for key := range fresh {
			stale = append(stale, key)
		}
		return stale, true, changed
	}
	for key := range fresh {
		if _, named := dirty.names[key.Name]; named && key.Kind == InstanceType {
			changed = true
			stale = append(stale, key)
		}
	}
	return stale, false, changed
}

func (n *networkRefresh) invalidateKey(key Key) error {
	delete(n.fresh, key)
	_, err := setInstanceNetwork(n.ctx, n.runtime, key, nil, NetworkObservation{})
	return err
}

func (n *networkRefresh) receive(result networkResult, open bool, stream *incusapi.Subscription) error {
	if !open {
		n.invalidateWorker()
		n.results = nil
		return nil
	}
	// Buffered invalidations have priority over a read completed on another
	// connection. The inventory loop will consume and route those events.
	if n.cancel == nil || len(stream.Events) != 0 || n.ctx.Err() != nil {
		return nil
	}
	if result.failed {
		for key := range n.fresh {
			if err := n.invalidateKey(key); err != nil {
				return err
			}
		}
		return nil
	}
	if time.Since(result.readAt) >= n.observer.networkRefresh*2 {
		return nil
	}
	accepted, err := setInstanceNetwork(n.ctx, n.runtime, result.key, &result.digest, result.network)
	if err != nil || !accepted {
		return err
	}
	if result.network.State != NetworkKnown {
		delete(n.fresh, result.key)
	} else {
		n.fresh[result.key] = result.readAt
	}
	return err
}

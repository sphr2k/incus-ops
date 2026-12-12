package observer

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/lxc/incus/v7/shared/api"
)

type inventoryScope struct {
	Scope
	feature string
	get     func(context.Context, string) (resource.Resource, error)
}

// inventoryList is one native list read. It covers one scope, or in cluster
// mode the scopes of every member for one kind and pool. A failure for one
// scope, returned in failed, leaves the other scopes covered.
type inventoryList struct {
	scopes []Scope
	read   func(context.Context) (items map[Scope][]resource.Resource, failed map[Scope]error, err error)
}

// addScope observes one scope through its own list.
func addScope[T any](c *Controller, scope Scope, feature string,
	list func(context.Context) ([]T, error),
	get func(context.Context, string) (*T, string, error),
	name func(T) string,
	item func(Key, T) (resource.Resource, error),
) {
	c.scopes = append(c.scopes, inventoryScope{Scope: scope, feature: feature, get: scopeGet(scope, get, name, item)})
	c.lists = append(c.lists, inventoryList{scopes: []Scope{scope}, read: func(ctx context.Context) (map[Scope][]resource.Resource, map[Scope]error, error) {
		values, err := list(ctx)
		if err != nil {
			return nil, nil, err
		}
		if values == nil {
			return nil, nil, errInvalidInventory
		}
		items := make([]resource.Resource, 0, len(values))
		seen := make(map[string]bool, len(values))
		for _, value := range values {
			identity := name(value)
			if !validSegment(identity) || seen[identity] {
				return nil, nil, errInvalidInventory
			}
			seen[identity] = true
			entry, err := item(Key{scope, identity}, value)
			if err != nil {
				return nil, nil, err
			}
			items = append(items, entry)
		}
		return map[Scope][]resource.Resource{scope: items}, nil, nil
	}})
}

// addMemberScopes observes one kind and pool on every member of a cluster
// through a single project-wide list, attributing entries by location. An
// entry a scope rejects, such as an instance Incus could not render on an
// offline member, fails that member's scope only. An entry without a
// location fails every member's scope. An entry on an unenrolled member does
// too when claimsName, because instance names are project-wide; custom volume
// names are per member and pool, so such volumes are outside coverage.
//
// Member scopes have no single reads: an event rereads the whole list, which
// the endpoint answers without asking any member.
func addMemberScopes[T any](c *Controller, scopes map[string]Scope, feature string, claimsName bool,
	list func(context.Context) ([]T, error),
	name, location func(T) string,
	item func(Key, T) (resource.Resource, error),
) {
	all := make([]Scope, 0, len(scopes))
	for _, member := range slices.Sorted(maps.Keys(scopes)) {
		scope := scopes[member]
		all = append(all, scope)
		c.scopes = append(c.scopes, inventoryScope{Scope: scope, feature: feature})
		kind := scope
		kind.Member = ""
		c.memberLists[kind] = len(c.lists)
	}
	c.lists = append(c.lists, inventoryList{scopes: all, read: func(ctx context.Context) (map[Scope][]resource.Resource, map[Scope]error, error) {
		values, err := list(ctx)
		if err != nil {
			return nil, nil, err
		}
		if values == nil {
			return nil, nil, errInvalidInventory
		}
		items := make(map[Scope][]resource.Resource, len(all))
		seen := make(map[Scope]map[string]bool, len(all))
		for _, scope := range all {
			items[scope] = []resource.Resource{}
			seen[scope] = make(map[string]bool)
		}
		failed := make(map[Scope]error)
		for _, value := range values {
			at := location(value)
			scope, enrolled := scopes[at]
			if !enrolled {
				if at == "" || !validSegment(at) || claimsName {
					for _, scope := range all {
						failed[scope] = errUnknownLocation
					}
				}
				continue
			}
			identity := name(value)
			if failed[scope] != nil {
				continue
			}
			if !validSegment(identity) || seen[scope][identity] {
				failed[scope] = errInvalidInventory
				continue
			}
			seen[scope][identity] = true
			entry, err := item(Key{scope, identity}, value)
			if err != nil {
				failed[scope] = err
				continue
			}
			items[scope] = append(items[scope], entry)
		}
		return items, failed, nil
	}})
}

func scopeGet[T any](scope Scope,
	get func(context.Context, string) (*T, string, error),
	name func(T) string,
	item func(Key, T) (resource.Resource, error),
) func(context.Context, string) (resource.Resource, error) {
	return func(ctx context.Context, identity string) (resource.Resource, error) {
		value, _, err := get(ctx, identity)
		if err != nil {
			return nil, err
		}
		if value == nil || name(*value) != identity {
			return nil, errInvalidInventory
		}
		return item(Key{scope, identity}, *value)
	}
}

var (
	errInvalidInventory = errors.New("invalid or duplicate Incus inventory identity")
	errUnknownLocation  = errors.New("inventory entry on an unknown Incus cluster member")
)

func validSegment(value string) bool {
	return value != "" && value != "." && value != ".." && strings.TrimSpace(value) == value && !strings.Contains(value, "/")
}

// fullInventory reads every eligible scope.
func (c *Controller) fullInventory(ctx context.Context, rt controller.Runtime, eligible map[Scope]bool, held map[Scope]error) error {
	want := maps.Clone(eligible)
	lists := make([]int, len(c.lists))
	for i := range lists {
		lists[i] = i
	}
	return c.readLists(ctx, rt, lists, func(scope Scope) bool { return want[scope] }, eligible, held)
}

// update applies targeted invalidations: a key of a project-wide scope is
// read on its own, and a member kind is reread from its project-wide list.
// The reread also retries the held member scopes of that list.
func (c *Controller) update(ctx context.Context, rt controller.Runtime, dirty invalidations, eligible map[Scope]bool, held map[Scope]error) error {
	if err := c.refresh(ctx, rt, dirty.keys, eligible); err != nil {
		return err
	}
	if len(dirty.lists) == 0 {
		return nil
	}
	want, retry := maps.Clone(eligible), maps.Clone(held)
	return c.readLists(ctx, rt, slices.Sorted(maps.Keys(dirty.lists)),
		func(scope Scope) bool { return want[scope] || retry[scope] != nil }, eligible, held)
}

// readLists reads the given lists and replaces the observations of every
// targeted scope. A scope that fails for its member alone loses eligibility
// and is recorded in held; its observations stay, since absence under
// incomplete coverage proves nothing. A targeted scope that reads cleanly
// becomes eligible and leaves held.
func (c *Controller) readLists(ctx context.Context, rt controller.Runtime, lists []int, target func(Scope) bool, eligible map[Scope]bool, held map[Scope]error) error {
	// Stage all native reads first. A failed list must never manufacture absence.
	desired := make(map[Scope][]resource.Resource)
	for _, i := range lists {
		list := c.lists[i]
		if !slices.ContainsFunc(list.scopes, target) {
			continue
		}
		items, failed, err := list.read(ctx)
		if err != nil {
			return err
		}
		for _, scope := range list.scopes {
			if !target(scope) {
				continue
			}
			if cause := failed[scope]; cause != nil {
				eligible[scope] = false
				held[scope] = cause
				continue
			}
			eligible[scope] = true
			delete(held, scope)
			desired[scope] = items[scope]
		}
	}
	for scope, items := range desired {
		seen := make(map[resource.ID]bool, len(items))
		for _, item := range items {
			seen[item.Metadata().ID()] = true
			if err := publishInventory(ctx, rt, item); err != nil {
				return err
			}
		}
		existing, err := rt.ListUncached(ctx, resource.NewMetadata(Namespace, scope.Kind, "", resource.VersionUndefined))
		if err != nil {
			return err
		}
		for _, item := range existing.Items {
			id := item.Metadata().ID()
			if inScope(id, scope) && !seen[id] {
				if err := remove(ctx, rt, item.Metadata()); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (c *Controller) refresh(ctx context.Context, rt controller.Runtime, keys map[Key]struct{}, scopes map[Scope]bool) error {
	for key := range keys {
		// Member scopes are reread as a whole and have no single reads.
		if !scopes[key.Scope] || c.byScope[key.Scope].get == nil {
			continue
		}
		item, err := c.byScope[key.Scope].get(ctx, key.Name)
		if api.StatusErrorCheck(err, http.StatusNotFound) {
			// This scope has already passed an authoritative inventory on
			// this subscription. Other errors invalidate coverage instead.
			if err := remove(ctx, rt, key.Pointer()); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if err := publishInventory(ctx, rt, item); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) listNetworks(ctx context.Context) ([]api.Network, error) {
	// Incus 7.7 can omit a failed network from the recursive list. Enumerate
	// names first and require an authoritative GET for each of those names.
	names, err := c.client.ListNetworkNames(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]api.Network, 0, len(names))
	for _, name := range names {
		if !validSegment(name) {
			return nil, errInvalidInventory
		}
		network, _, err := c.client.GetNetwork(ctx, name)
		if err != nil {
			return nil, err
		}
		if network == nil || network.Name != name {
			return nil, errInvalidInventory
		}
		result = append(result, *network)
	}
	return result, nil
}

// publishInventory publishes an inventory read. An instance read carries no
// network state, so a running instance with unchanged configuration keeps
// the network observation the refresh recorded; network invalidation stales
// it where an event requires.
func publishInventory(ctx context.Context, rt controller.Runtime, item resource.Resource) error {
	read, ok := item.(*ObservedInstance)
	if !ok {
		return publish(ctx, rt, item)
	}
	return rt.Modify(ctx, item, func(existing resource.Resource) error {
		if matched, ok := existing.(*ObservedInstance); ok {
			*matched.TypedSpec() = keepNetwork(*matched.TypedSpec(), *read.TypedSpec())
		}
		return nil
	})
}

// keepNetwork returns an instance read with the previous network
// observation when the read leaves the instance running and unchanged.
func keepNetwork(previous, read InstanceSpec) InstanceSpec {
	if read.Power == api.Running && previous.Power == read.Power && previous.Observation == read.Observation {
		read.Network = previous.Network
	}
	return read
}

func publish(ctx context.Context, rt controller.Runtime, item resource.Resource) error {
	return rt.Modify(ctx, item, func(existing resource.Resource) error {
		switch matched := existing.(type) {
		case *ObservedInstance:
			*matched.TypedSpec() = *item.(*ObservedInstance).TypedSpec()
		case *ObservedVolume:
			*matched.TypedSpec() = *item.(*ObservedVolume).TypedSpec()
		case *ObservedProfile:
			*matched.TypedSpec() = *item.(*ObservedProfile).TypedSpec()
		case *ObservedNetwork:
			*matched.TypedSpec() = *item.(*ObservedNetwork).TypedSpec()
		case *Coverage:
			*matched.TypedSpec() = *item.(*Coverage).TypedSpec()
		}
		return nil
	})
}

func remove(ctx context.Context, rt controller.Runtime, pointer resource.Pointer) error {
	// Observations are derived state. Only the observer owns them and consumers
	// attach no finalizers. Destroy affects the COSI resource alone.
	err := rt.Destroy(ctx, pointer)
	if state.IsNotFoundError(err) {
		return nil
	}
	return err
}

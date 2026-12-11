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
func addMemberScopes[T any](c *Controller, scopes map[string]Scope, feature string, claimsName bool,
	list func(context.Context) ([]T, error),
	get func(member string) func(context.Context, string) (*T, string, error),
	name, location func(T) string,
	item func(Key, T) (resource.Resource, error),
) {
	all := make([]Scope, 0, len(scopes))
	for _, member := range slices.Sorted(maps.Keys(scopes)) {
		scope := scopes[member]
		all = append(all, scope)
		c.scopes = append(c.scopes, inventoryScope{Scope: scope, feature: feature, get: scopeGet(scope, get(member), name, item)})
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

// fullInventory reads every eligible scope. A scope that fails for its
// member alone is withdrawn from scopes and recorded in held; its previous
// observations stay, since absence under incomplete coverage proves nothing.
func (c *Controller) fullInventory(ctx context.Context, rt controller.Runtime, scopes map[Scope]bool, held map[Scope]error) error {
	// Stage all native reads first. A failed list must never manufacture absence.
	desired := make(map[Scope][]resource.Resource, len(scopes))
	for _, list := range c.lists {
		if !slices.ContainsFunc(list.scopes, func(scope Scope) bool { return scopes[scope] }) {
			continue
		}
		items, failed, err := list.read(ctx)
		if err != nil {
			return err
		}
		for _, scope := range list.scopes {
			if !scopes[scope] {
				continue
			}
			if cause := failed[scope]; cause != nil {
				scopes[scope] = false
				held[scope] = cause
				continue
			}
			desired[scope] = items[scope]
		}
	}
	for scope, items := range desired {
		seen := make(map[resource.ID]bool, len(items))
		for _, item := range items {
			seen[item.Metadata().ID()] = true
			if err := publish(ctx, rt, item); err != nil {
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
		if !scopes[key.Scope] {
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
		if err := publish(ctx, rt, item); err != nil {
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

package observer

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/lxc/incus/v7/shared/api"
)

type inventoryScope struct {
	Scope
	feature string
	list    func(context.Context) ([]resource.Resource, error)
	get     func(context.Context, string) (resource.Resource, error)
}

func newScope[T any](scope Scope, feature string,
	list func(context.Context) ([]T, error),
	get func(context.Context, string) (*T, string, error),
	name func(T) string,
	item func(Key, T) (resource.Resource, error),
) inventoryScope {
	return inventoryScope{
		Scope: scope, feature: feature,
		list: func(ctx context.Context) ([]resource.Resource, error) {
			values, err := list(ctx)
			if err != nil {
				return nil, err
			}
			if values == nil {
				return nil, errInvalidInventory
			}
			items := make([]resource.Resource, 0, len(values))
			seen := make(map[string]bool, len(values))
			for _, value := range values {
				identity := name(value)
				if !validSegment(identity) || seen[identity] {
					return nil, errInvalidInventory
				}
				seen[identity] = true
				entry, err := item(Key{scope, identity}, value)
				if err != nil {
					return nil, err
				}
				items = append(items, entry)
			}
			return items, nil
		},
		get: func(ctx context.Context, identity string) (resource.Resource, error) {
			value, _, err := get(ctx, identity)
			if err != nil {
				return nil, err
			}
			if value == nil || name(*value) != identity {
				return nil, errInvalidInventory
			}
			return item(Key{scope, identity}, *value)
		},
	}
}

var errInvalidInventory = errors.New("invalid or duplicate Incus inventory identity")

func validSegment(value string) bool {
	return value != "" && value != "." && value != ".." && strings.TrimSpace(value) == value && !strings.Contains(value, "/")
}

func (c *Controller) fullInventory(ctx context.Context, rt controller.Runtime, scopes map[Scope]bool) error {
	// Stage all native reads first. A failed list must never manufacture absence.
	desired := make(map[Scope][]resource.Resource, len(scopes))
	for _, scope := range c.scopes {
		if !scopes[scope.Scope] {
			continue
		}
		items, err := scope.list(ctx)
		if err != nil {
			return err
		}
		desired[scope.Scope] = items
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
		prefix := scope.Project + "/" + scope.Pool + "/"
		for _, item := range existing.Items {
			id := item.Metadata().ID()
			if strings.HasPrefix(id, prefix) && !seen[id] {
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

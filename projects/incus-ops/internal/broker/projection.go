package broker

import (
	"context"
	"maps"
	"slices"

	"github.com/sphr2k/incus-ops/internal/policy"
)

// These source-less resolutions support in-process fixtures. The running
// broker has no provider and serves only material pushed by the reconciler.
func (b *Binding) resolveValues(ctx context.Context) (map[string]string, error) {
	return b.resolveSelection(ctx, b.keys)
}

func (b *Binding) resolveSelection(ctx context.Context, ids []string) (map[string]string, error) {
	if b.resolver.provider == nil {
		return nil, ErrProviderUnavailable
	}
	if len(b.outputs) == 0 {
		return b.resolver.provider.Resolve(ctx, ids)
	}
	plans := make(map[string]policy.ProjectionPlan, len(ids))
	keys := make(map[string]bool)
	for _, id := range ids {
		projection, selected := b.outputs[id]
		if !selected {
			projection = policy.Projection{Key: id}
		}
		plan, err := projection.Plan()
		if err != nil {
			return nil, ErrProviderResponse
		}
		if projection.Structured != nil {
			return nil, ErrProviderUnavailable
		}
		for _, input := range plan.Inputs {
			if input.Certificate != nil || input.Source.LocalFile != nil || input.Source.Doppler != nil {
				return nil, ErrProviderUnavailable
			}
			keys[input.Key] = true
		}
		plans[id] = plan
	}
	raw, err := b.resolver.provider.Resolve(ctx, slices.Sorted(maps.Keys(keys)))
	if err != nil {
		return nil, err
	}
	values := make(map[string]string, len(ids))
	for id, plan := range plans {
		value, err := plan.Render(raw)
		if err != nil {
			return nil, ErrProviderResponse
		}
		values[id] = value
	}
	return values, nil
}

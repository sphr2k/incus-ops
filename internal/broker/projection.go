package broker

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type selection struct {
	source  policy.ProviderSource
	keys    map[string]bool
	outputs map[string]policy.ProjectionPlan
}

func (b *Binding) resolveValues(ctx context.Context, freshSince time.Time) (map[string]string, error) {
	if len(b.outputs) == 0 {
		if b.resolver.provider == nil {
			return nil, ErrProviderUnavailable
		}
		return b.resolver.provider.Resolve(ctx, b.keys)
	}
	groups := make(map[string]*selection)
	for _, id := range b.keys {
		projection, selected := b.outputs[id]
		if !selected {
			projection = policy.Projection{Key: id}
		}
		plan, err := projection.Plan()
		if err != nil {
			return nil, ErrProviderResponse
		}
		source, _ := json.Marshal(projection.Source)
		group := groups[string(source)]
		if group == nil {
			group = &selection{source: projection.Source, keys: make(map[string]bool), outputs: make(map[string]policy.ProjectionPlan)}
			groups[string(source)] = group
		}
		for _, key := range plan.Keys {
			group.keys[key] = true
		}
		group.outputs[id] = plan
	}
	values := make(map[string]string, len(b.keys))
	size := 0
	for _, group := range groups {
		raw, err := b.resolver.readSourceSince(ctx, group.source, slices.Sorted(maps.Keys(group.keys)), freshSince)
		if err != nil {
			return nil, err
		}
		for id, output := range group.outputs {
			value, err := output.Render(raw)
			if err != nil {
				return nil, ErrProviderResponse
			}
			size += len(value)
			if size > maxResponseBytes {
				return nil, ErrProviderResponse
			}
			values[id] = value
		}
	}
	return values, nil
}

func (r *Resolver) readSource(ctx context.Context, source policy.ProviderSource, keys []string) (map[string]string, error) {
	return r.readSourceSince(ctx, source, keys, time.Time{})
}

func (r *Resolver) readSourceSince(ctx context.Context, source policy.ProviderSource, keys []string, freshSince time.Time) (map[string]string, error) {
	switch {
	case source.LocalFile != nil:
		result := make(map[string]string, len(keys))
		size := 0
		for _, key := range keys {
			if ctx.Err() != nil {
				return nil, ErrProviderUnavailable
			}
			raw, err := readLocalCredential(r.credentialsDir, *source.LocalFile, key, maxResponseBytes-size)
			if err != nil {
				return nil, err
			}
			size += len(raw)
			result[key] = string(raw)
			clear(raw)
		}
		return result, nil
	case source.Doppler != nil:
		config := source.Doppler
		raw, err := readLocalCredential(r.credentialsDir, config.Token, config.TokenKey, 1024)
		if err != nil {
			return nil, err
		}
		token := strings.TrimSpace(string(raw))
		clear(raw)
		if !serviceToken.MatchString(token) {
			return nil, ErrProviderDenied
		}
		provider := newDoppler(dopplerEndpoint, token, r.dopplerTransport)
		provider.project, provider.config = config.Project, config.Config
		if config.MaxAge == 0 {
			return provider.Resolve(ctx, keys)
		}
		return r.snapshots.resolve(ctx, *config, provider, keys, freshSince)
	case r.provider != nil:
		return r.provider.Resolve(ctx, keys)
	default:
		return nil, ErrProviderUnavailable
	}
}

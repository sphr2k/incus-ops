package broker

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"text/template"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type selection struct {
	source  policy.ProviderSource
	keys    map[string]bool
	outputs map[string]plannedOutput
}

type plannedOutput struct {
	projection policy.Projection
	template   *template.Template
}

func (b *Binding) resolveValues(ctx context.Context) (map[string]string, error) {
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
		keys, t, err := projection.Plan()
		if err != nil {
			return nil, ErrProviderResponse
		}
		source, _ := json.Marshal(projection.Source)
		group := groups[string(source)]
		if group == nil {
			group = &selection{source: projection.Source, keys: make(map[string]bool), outputs: make(map[string]plannedOutput)}
			groups[string(source)] = group
		}
		for _, key := range keys {
			group.keys[key] = true
		}
		group.outputs[id] = plannedOutput{projection, t}
	}
	values := make(map[string]string, len(b.keys))
	size := 0
	for _, group := range groups {
		raw, err := b.resolver.readSource(ctx, group.source, slices.Sorted(maps.Keys(group.keys)))
		if err != nil {
			return nil, err
		}
		for id, output := range group.outputs {
			value, err := output.projection.Render(raw, output.template)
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

var declaredDopplerTransport = &http.Transport{ForceAttemptHTTP2: true}

func (r *Resolver) readSource(ctx context.Context, source policy.ProviderSource, keys []string) (map[string]string, error) {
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
		provider := newDoppler(dopplerEndpoint, token, declaredDopplerTransport)
		provider.project, provider.config = config.Project, config.Config
		return provider.Resolve(ctx, keys)
	case r.provider != nil:
		return r.provider.Resolve(ctx, keys)
	default:
		return nil, ErrProviderUnavailable
	}
}

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type selection struct {
	source policy.ProviderSource
	keys   map[string]bool
}

func (b *Binding) resolveValues(ctx context.Context, freshSince time.Time) (map[string]string, error) {
	if len(b.outputs) == 0 {
		if b.resolver.provider == nil {
			return nil, ErrProviderUnavailable
		}
		return b.resolver.provider.Resolve(ctx, b.keys)
	}
	return b.resolveSelection(ctx, b.keys, freshSince)
}

func (b *Binding) resolveSelection(ctx context.Context, ids []string, freshSince time.Time) (map[string]string, error) {
	plans := make(map[string]policy.ProjectionPlan, len(ids))
	projs := make(map[string]policy.Projection, len(ids))
	groups := make(map[string]*selection)
	certNeeds := make(map[policy.CertificateSource]bool)

	addSource := func(src policy.ProviderSource, key string) {
		raw, _ := json.Marshal(src)
		g := groups[string(raw)]
		if g == nil {
			g = &selection{source: src, keys: make(map[string]bool)}
			groups[string(raw)] = g
		}
		g.keys[key] = true
	}

	for _, id := range ids {
		projection, selected := b.outputs[id]
		if !selected {
			projection = policy.Projection{Key: id}
		}
		plan, err := projection.Plan()
		if err != nil {
			return nil, ErrProviderResponse
		}
		plans[id] = plan
		projs[id] = projection
		for _, inp := range plan.Inputs {
			if inp.Certificate != nil {
				certNeeds[*inp.Certificate] = true
			} else {
				addSource(inp.Source, inp.Key)
			}
		}
	}

	// Fetch batched provider keys once per effective ProviderSource.
	fetchedBySource := make(map[string]map[string]string, len(groups))
	for srcKey, group := range groups {
		raw, err := b.resolver.readSourceSince(ctx, group.source, slices.Sorted(maps.Keys(group.keys)), freshSince)
		if err != nil {
			return nil, err
		}
		fetchedBySource[srcKey] = raw
	}

	// Fetch required certificate exports, reading matching generation once per cert name.
	certValues := make(map[policy.CertificateSource]string, len(certNeeds))
	if len(certNeeds) > 0 {
		byCertName := make(map[string][]policy.CertificateSource)
		for cs := range certNeeds {
			byCertName[cs.Name] = append(byCertName[cs.Name], cs)
		}
		for certName, parts := range byCertName {
			genValues, err := b.resolver.readCertificateGeneration(certName, parts)
			if err != nil {
				return nil, err
			}
			maps.Copy(certValues, genValues)
		}
	}

	resolveSub := func(sub policy.Projection) (string, error) {
		subPlan, err := sub.Plan()
		if err != nil {
			return "", ErrProviderResponse
		}
		if sub.Certificate != nil {
			raw, ok := certValues[*sub.Certificate]
			if !ok {
				return "", ErrSecretMissing
			}
			out, err := subPlan.RenderCertificate(raw)
			if err != nil {
				return "", ErrProviderResponse
			}
			return out, nil
		}
		srcKey, _ := json.Marshal(sub.Source)
		out, err := subPlan.Render(fetchedBySource[string(srcKey)])
		if err != nil {
			return "", ErrProviderResponse
		}
		return out, nil
	}

	values := make(map[string]string, len(ids))
	size := 0
	for _, id := range ids {
		proj := projs[id]
		plan := plans[id]
		var value string
		var err error
		if proj.Structured != nil {
			value, err = plan.RenderStructured(func(_ string, sub policy.Projection) (string, error) {
				return resolveSub(sub)
			})
		} else {
			value, err = resolveSub(proj)
		}
		if err != nil {
			return nil, err
		}
		size += len(value)
		if size > maxResponseBytes {
			return nil, ErrProviderResponse
		}
		values[id] = value
	}
	return values, nil
}

// readCertificateGeneration reads matching Chain/PrivateKey from a single
// exported generation directory under certExportDir/{certName}/{generation}/.
func (r *Resolver) readCertificateGeneration(certName string, parts []policy.CertificateSource) (map[policy.CertificateSource]string, error) {
	if r.certExportDir == "" || !policy.ValidFileKey(certName) {
		return nil, ErrSecretMissing
	}
	exportRoot, err := os.OpenRoot(r.certExportDir)
	if err != nil {
		return nil, ErrProviderUnavailable
	}
	defer func() { _ = exportRoot.Close() }()

	certRoot, err := exportRoot.OpenRoot(certName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrSecretMissing
		}
		return nil, ErrProviderUnavailable
	}
	defer func() { _ = certRoot.Close() }()

	genBytes, err := policy.ReadFile(certRoot, "current", 128)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrSecretMissing
		}
		return nil, ErrProviderResponse
	}
	gen := strings.TrimSpace(string(genBytes))
	if !policy.ValidFileKey(gen) {
		return nil, ErrProviderResponse
	}
	genRoot, err := certRoot.OpenRoot(gen)
	if err != nil {
		return nil, ErrSecretMissing
	}
	defer func() { _ = genRoot.Close() }()

	out := make(map[policy.CertificateSource]string, len(parts))
	for _, part := range parts {
		filename := "chain.pem"
		if part.Part == policy.CertificatePrivateKey {
			filename = "key.pem"
		}
		raw, err := policy.ReadFile(genRoot, path.Clean(filename), policy.MaxResolutionBody)
		if err != nil {
			return nil, ErrSecretMissing
		}
		out[part] = string(raw)
		clear(raw)
	}
	return out, nil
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

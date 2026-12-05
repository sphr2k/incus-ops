package broker

import (
	"context"
	"crypto/sha256"
	"sync"
	"time"

	"github.com/sphr2k/incus-ops/internal/policy"
)

type dopplerSnapshots struct {
	mu      sync.Mutex
	sources map[policy.DopplerSource]*dopplerSnapshot
}

type dopplerSnapshot struct {
	pending chan struct{}
	values  map[string]*string
	token   [sha256.Size]byte
	fetched time.Time
}

// resolve shares a successful download across readers of one source. A
// management refresh can require a snapshot fetched after its round started.
func (c *dopplerSnapshots) resolve(ctx context.Context, source policy.DopplerSource, provider *Doppler,
	keys []string, freshSince time.Time,
) (map[string]string, error) {
	selection, err := secretSelection(keys)
	if err != nil {
		return nil, err
	}
	token := sha256.Sum256([]byte(provider.token))
	for {
		c.mu.Lock()
		if ctx.Err() != nil {
			c.mu.Unlock()
			return nil, ErrProviderUnavailable
		}
		entry := c.sources[source]
		if entry == nil {
			entry = &dopplerSnapshot{}
			if c.sources == nil {
				c.sources = make(map[policy.DopplerSource]*dopplerSnapshot)
			}
			c.sources[source] = entry
		}
		current := time.Since(entry.fetched) < source.MaxAge
		if !freshSince.IsZero() {
			current = !entry.fetched.Before(freshSince)
		}
		if current && entry.values != nil && entry.token == token {
			values := entry.values
			c.mu.Unlock()
			return selectSecrets(values, selection)
		}
		if entry.pending != nil {
			wait := entry.pending
			c.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ErrProviderUnavailable
			}
		}

		entry.values = nil
		entry.pending = make(chan struct{})
		c.mu.Unlock()

		values, err := provider.download(ctx, nil)

		c.mu.Lock()
		if err == nil && ctx.Err() != nil {
			err = ErrProviderUnavailable
		}
		if err == nil {
			entry.values, entry.token, entry.fetched = values, token, time.Now()
		}
		close(entry.pending)
		entry.pending = nil
		c.mu.Unlock()

		if err != nil {
			return nil, err
		}
		return selectSecrets(values, selection)
	}
}

// retain releases snapshots whose source has no binding in the active policy.
func (c *dopplerSnapshots) retain(bindings []policy.Binding) {
	active := make(map[policy.DopplerSource]bool)
	for _, binding := range bindings {
		for _, output := range binding.Outputs {
			if source := output.Source.Doppler; source != nil && source.MaxAge > 0 {
				active[*source] = true
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for source := range c.sources {
		if !active[source] {
			delete(c.sources, source)
		}
	}
}

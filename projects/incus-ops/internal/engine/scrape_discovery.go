package engine

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/observer"
	"github.com/sphr2k/incus-ops/internal/scrapediscovery"
	"github.com/sphr2k/incus-ops/internal/telemetry"
)

type scrapeDiscoveryController struct {
	store   state.State
	project string
	native  *incusapi.Writer
	owner   uuid.UUID
	pool    string
	metrics *telemetry.Reconcile
}

func (*scrapeDiscoveryController) Name() string { return "ScrapeDiscoveryController" }

func (*scrapeDiscoveryController) Inputs() []controller.Input {
	return []controller.Input{
		{Namespace: observer.Namespace, Type: sourceType, Kind: controller.InputWeak},
		{Namespace: observer.Namespace, Type: observer.InstanceType, Kind: controller.InputWeak},
		{Namespace: observer.Namespace, Type: observer.CoverageType, Kind: controller.InputWeak},
	}
}

func (*scrapeDiscoveryController) Outputs() []controller.Output { return nil }

func (c *scrapeDiscoveryController) Run(ctx context.Context, rt controller.Runtime, logger *zap.Logger) error {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	published := make(map[string][]byte)
	initialized, failed := false, false
	nextVerify := time.Now().Add(time.Minute)
	for ctx.Err() == nil {
		active, err := readSource(ctx, c.store)
		if err == nil {
			verify := !time.Now().Before(nextVerify)
			err = c.sync(ctx, active, published, verify, !initialized)
			if err == nil && !initialized {
				initialized = true
				continue
			}
			if verify {
				nextVerify = time.Now().Add(time.Minute)
			}
		}
		c.metrics.ScrapeDiscoveryStale(err != nil)
		if err != nil && !failed {
			logger.Warn("scrape discovery output is stale")
		}
		failed = err != nil
		rt.ResetRestartBackoff()
		select {
		case <-ctx.Done():
			return nil
		case <-rt.EventCh():
		case <-ticker.C:
		}
	}
	return nil
}

var emptyDiscovery = []byte("[]")

func (c *scrapeDiscoveryController) initialize(ctx context.Context, published map[string][]byte) error {
	query, cancel := context.WithTimeout(ctx, 5*time.Second)
	consumers, err := c.native.ScrapeDiscoveryConsumers(query, c.pool, c.owner)
	cancel()
	if err != nil {
		return err
	}
	var failures error
	for _, consumer := range consumers {
		if bytes.Equal(published[consumer], emptyDiscovery) {
			continue
		}
		if err := c.publish(ctx, consumer, emptyDiscovery, false); err != nil && !errors.Is(err, incusapi.ErrScrapeDiscoveryVolumeMissing) {
			failures = errors.Join(failures, err)
		} else {
			published[consumer] = emptyDiscovery
		}
	}
	return failures
}

func (c *scrapeDiscoveryController) sync(ctx context.Context, active sourceSpec, published map[string][]byte, verify, initialize bool) error {
	// Both startup clearing and file replacement remove omitted targets.
	// Keep the last published files until a complete source is available.
	if active.graph == nil || active.graph.inclusion.Partial() {
		return errors.New("scrape discovery needs a complete source")
	}
	if initialize {
		return c.initialize(ctx, published)
	}
	next := make(map[string][]byte)
	if g := active.graph; g != nil && g.handedOff && g.incusOps != nil && g.incusOps.Metadata.Project == c.project {
		data, err := c.desired(ctx, g)
		if err != nil {
			return err
		}
		for _, ref := range g.incusOps.Spec.ScrapeConsumers {
			next[ref.Name] = data
		}
	}
	var failures error
	// Clear retired volumes even if the old consumer instance is retained.
	for _, consumer := range slices.Sorted(maps.Keys(published)) {
		if _, wanted := next[consumer]; wanted {
			continue
		}
		if err := c.publish(ctx, consumer, emptyDiscovery, false); err != nil && !errors.Is(err, incusapi.ErrScrapeDiscoveryVolumeMissing) {
			failures = errors.Join(failures, err)
		} else {
			delete(published, consumer)
		}
	}
	for _, consumer := range slices.Sorted(maps.Keys(next)) {
		data := next[consumer]
		if verify {
			query, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := c.native.VerifyScrapeDiscoveryVolume(query, c.pool, c.owner, consumer)
			cancel()
			if err != nil {
				delete(published, consumer)
			}
		}
		if !verify && bytes.Equal(published[consumer], data) {
			continue
		}
		if _, known := published[consumer]; !known {
			// A new volume always starts with an empty file. Creating
			// native storage requires fresh verification of the source.
			if !active.Fresh {
				failures = errors.Join(failures, incusapi.ErrScrapeDiscoveryVolume)
				continue
			}
			if err := c.publish(ctx, consumer, emptyDiscovery, true); err != nil {
				failures = errors.Join(failures, err)
				continue
			}
			published[consumer] = emptyDiscovery
			if bytes.Equal(data, emptyDiscovery) {
				continue
			}
		}
		if err := c.publish(ctx, consumer, data, false); err != nil {
			if errors.Is(err, incusapi.ErrScrapeDiscoveryVolumeMissing) {
				delete(published, consumer)
			}
			failures = errors.Join(failures, err)
		} else {
			published[consumer] = data
		}
	}
	return failures
}

func (c *scrapeDiscoveryController) publish(ctx context.Context, consumer string, data []byte, create bool) error {
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.native.PublishScrapeDiscovery(bounded, c.pool, c.owner, consumer, data, create)
}

func (c *scrapeDiscoveryController) desired(ctx context.Context, g *graph) ([]byte, error) {
	// An invalid Git candidate leaves the last accepted graph in place.
	// Coverage controls dynamic targets independently of Git freshness.
	scope := observer.Scope{Kind: observer.InstanceType, Project: c.project}
	instances := make(map[observer.Key]observer.InstanceSpec)
	coverage, err := c.store.Get(ctx, scope.CoveragePointer())
	if state.IsNotFoundError(err) {
		return scrapediscovery.Render(g.scrapeTargets, instances)
	}
	if err != nil {
		return nil, err
	}
	report := coverage.(*observer.Coverage).TypedSpec()
	if !report.Connected || !report.Complete {
		return scrapediscovery.Render(g.scrapeTargets, instances)
	}
	for _, target := range g.scrapeTargets {
		ref := target.Spec.InstanceRef
		if ref == nil {
			continue
		}
		key := observer.Key{Scope: scope, Name: ref.Name}
		if _, read := instances[key]; read {
			continue
		}
		item, err := c.store.Get(ctx, key.Pointer())
		if state.IsNotFoundError(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		instances[key] = *item.(*observer.ObservedInstance).TypedSpec()
	}

	// Guard against invalidation across the non-atomic COSI reads.
	current, err := c.store.Get(ctx, scope.CoveragePointer())
	if state.IsNotFoundError(err) {
		clear(instances)
	} else if err != nil {
		return nil, err
	} else if !current.Metadata().Version().Equal(coverage.Metadata().Version()) {
		clear(instances)
	}
	return scrapediscovery.Render(g.scrapeTargets, instances)
}

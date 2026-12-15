package engine

import (
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestScrapeDiscoveryHoldsIncompleteSource(t *testing.T) {
	// A nil native writer also proves that startup and periodic verification
	// never reach the volume API while a replacement would be incomplete.
	controller := &scrapeDiscoveryController{}
	const previous = `[{"targets":["app:8080"]}]`
	for _, active := range []sourceSpec{
		{},
		{Fresh: true, graph: &graph{inclusion: manifest.Inclusion{Unknown: true}}},
		{Fresh: true, graph: &graph{inclusion: manifest.Inclusion{Invalid: []manifest.Identity{
			{Kind: manifest.ScrapeTargetKind, Project: "lab", Name: "app"},
		}}}},
	} {
		for _, startup := range []bool{true, false} {
			published := map[string][]byte{"metrics": []byte(previous)}
			if err := controller.sync(t.Context(), active, published, true, startup); err == nil {
				t.Fatal("incomplete discovery was reported current")
			}
			if string(published["metrics"]) != previous {
				t.Fatal("last discovery output was discarded")
			}
		}
	}
}

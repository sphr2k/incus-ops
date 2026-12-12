package incusapi

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestBootstrapVolumeDecision(t *testing.T) {
	owner, identity := uuid.New(), "sha256:"+"1"
	owned := &api.StorageVolume{Name: "ops-journal", Type: "custom", ContentType: "filesystem", Project: "ops",
		Config: map[string]string{BootstrapOwnerKey: owner.String(), BootstrapIdentityKey: identity, "security.shifted": "true"}}
	notFound := api.StatusErrorf(http.StatusNotFound, "not found")
	for name, tc := range map[string]struct {
		live      *api.StorageVolume
		err       error
		handedOff bool
		action    string
	}{
		"missing before handoff": {nil, notFound, false, "create"},
		// A handed-off volume is retained state and never recreated.
		"missing after handoff": {nil, notFound, true, "blocked"},
		"owned":                 {owned, nil, true, "unchanged"},
		"foreign owner": {&api.StorageVolume{Name: "ops-journal", Type: "custom", ContentType: "filesystem",
			Config: map[string]string{BootstrapOwnerKey: uuid.NewString(), BootstrapIdentityKey: identity, "security.shifted": "true"}}, nil, false, "blocked"},
	} {
		if got := compareBootstrapVolume(tc.live, "etag", tc.err, "ops", "ops-journal", owner, identity, tc.handedOff); got.Action != tc.action {
			t.Errorf("%s: %s (%s)", name, got.Action, got.Blocker)
		}
	}
}

func TestBootstrapNetworkDecision(t *testing.T) {
	declared := manifest.Network{Metadata: manifest.Metadata{Name: "ops-net"}, Spec: manifest.NetworkSpec{Project: "ops", Type: "bridge"}}
	for name, tc := range map[string]struct {
		view      networkView
		existing  bool
		handedOff bool
		action    string
	}{
		"missing and creatable":         {networkView{missing: true, creatable: true}, false, false, "create"},
		"missing on a scoped member":    {networkView{missing: true, creatable: true, memberScoped: true}, false, false, "blocked"},
		"missing after the handoff":     {networkView{missing: true, creatable: true, err: api.StatusErrorf(http.StatusNotFound, "")}, false, true, "blocked"},
		"missing but declared existing": {networkView{missing: true, creatable: true, err: api.StatusErrorf(http.StatusNotFound, "")}, true, false, "blocked"},
		"unsupported type":              {networkView{missing: true, err: api.StatusErrorf(http.StatusNotFound, "")}, false, false, "blocked"},
		"existing and unmanaged":        {networkView{live: &api.Network{Name: "ops-net", Type: "bridge"}}, true, false, "blocked"},
		"existing and declared existing": {networkView{live: &api.Network{Name: "ops-net", Type: "bridge", Managed: true,
			Status: api.NetworkStatusCreated}}, true, false, "unchanged"},
	} {
		network := declared
		network.Spec.Existing = tc.existing
		if got := compareBootstrapNetwork(tc.view, network, uuid.New(), tc.handedOff); got.Action != tc.action {
			t.Errorf("%s: %s (%s)", name, got.Action, got.Blocker)
		}
	}
}

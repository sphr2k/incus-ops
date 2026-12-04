//go:build linux || darwin

package engine

import (
	"bytes"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestPolicyPublicationRefusesAnOlderOrEquivocatedBundle(t *testing.T) {
	cfg := BrokerPolicyConfig{PolicyDir: t.TempDir(), AckDir: t.TempDir(), Epoch: uuid.New()}
	volumes, err := openPolicyVolumes(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = volumes.close() })
	if duplicate, err := openPolicyVolumes(cfg); err == nil {
		_ = duplicate.close()
		t.Fatal("second reconciler acquired the policy writer volume")
	}
	makePublication := func(generation uint64, epoch uuid.UUID) journal.PolicyPublication {
		t.Helper()
		raw, rev, err := (policy.Bundle{
			Version: policy.Version, Generation: generation, Epoch: epoch, Bindings: []policy.Binding{},
		}).Encode()
		if err != nil {
			t.Fatal(err)
		}
		return journal.PolicyPublication{Revision: rev, Data: raw}
	}
	current := makePublication(2, cfg.Epoch)
	if err := volumes.publish(current); err != nil {
		t.Fatal(err)
	}
	differentRaw := append(bytes.Clone(current.Data), '\n')
	different, err := policy.DecodeBundle(differentRaw)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []journal.PolicyPublication{
		makePublication(1, cfg.Epoch), makePublication(3, uuid.New()),
		{Revision: different.Revision, Data: differentRaw},
	} {
		if err := volumes.publish(invalid); !errors.Is(err, errPolicyConflict) {
			t.Fatalf("unsafe publication returned %v", err)
		}
	}
	bundle, err := policy.ReadBundle(volumes.outgoing)
	if err != nil || bundle.Revision != current.Revision {
		t.Fatal("unsafe publication changed the broker's input")
	}
}

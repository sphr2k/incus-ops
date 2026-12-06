package policy

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestBundleUsesStableRevisionAndRejectsAmbiguousDocuments(t *testing.T) {
	bundle := Bundle{Version: Version, Epoch: uuid.New(), Generation: 1, Bindings: []Binding{
		{ID: "b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ResourceID: uuid.New(), Provider: Doppler, Project: "example", Instance: "alpha", Env: map[string]string{"ONLY": "KEY_A"}},
		{ID: "b-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ResourceID: uuid.New(), Provider: Doppler, Project: "example", Instance: "beta", Env: map[string]string{"ONLY": "KEY_B"}},
	}}
	raw, want, err := bundle.Encode()
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(bundle.Bindings)
	encoded, again, err := bundle.Encode()
	if err != nil || again != want || !bytes.Equal(encoded, raw) {
		t.Fatal("encoder reordered a stable document")
	}
	current, err := DecodeBundle(raw)
	if err != nil || current.Revision != want || len(current.Bundle.Bindings) != 2 {
		t.Fatal("decoded bytes did not match the encoded revision")
	}
	for _, invalid := range [][]byte{
		bytes.Replace(raw, []byte(`"generation":1`), []byte(`"generation":1,"generation":2`), 1),
		bytes.Replace(raw, []byte(`"ONLY":"KEY_A"`), []byte(`"ONLY":"KEY_A","ONLY":"KEY_B"`), 1),
		bytes.Replace(raw, []byte(`"ONLY":"KEY_A"`), []byte(`"PATH":"KEY_A"`), 1),
		bytes.Replace(raw, []byte(`"provider":"doppler"`), []byte(`"provider":"doppler","socket":"/unexpected"`), 1),
	} {
		if _, err := DecodeBundle(invalid); !errors.Is(err, ErrMalformed) {
			t.Fatal("ambiguous or unsafe policy was accepted")
		}
	}
}

func TestAckRequiresExactRevisionBindingAndFreshness(t *testing.T) {
	now := time.Now().UTC()
	id := "b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	rev := Revision{Epoch: uuid.New(), Generation: 2, Hash: hash([]byte("synthetic-policy"))}
	ack := Ack{Version: Version, Revision: rev, Ready: []string{id}, RefreshedAt: now.Add(-time.Second)}
	if err := ack.Confirm(rev, id, now, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	other := rev
	other.Hash = hash([]byte("other-policy"))
	if err := ack.Confirm(other, id, now, 5*time.Second); err == nil {
		t.Fatal("wrong policy digest authorized a start")
	}
	if err := ack.Confirm(rev, "b-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", now, 5*time.Second); err == nil {
		t.Fatal("unacknowledged binding authorized a start")
	}
	if err := ack.Confirm(rev, id, now.Add(5*time.Second), 5*time.Second); err == nil {
		t.Fatal("stale broker heartbeat authorized a start")
	}
	if err := ack.Confirm(rev, id, now.Add(-2*time.Second), 5*time.Second); err == nil {
		t.Fatal("clock regression authorized a start")
	}
}

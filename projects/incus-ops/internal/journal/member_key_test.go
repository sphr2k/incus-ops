package journal

import (
	"errors"
	"testing"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestLocalVolumeKeysUseEnrollmentIncarnation(t *testing.T) {
	key := manifest.Identity{Kind: manifest.StorageVolumeKind, Project: "lab", Pool: "local", Name: "data"}
	standalone, err := keyID(key)
	if err != nil || standalone != "StorageVolume/lab/local/data" {
		t.Fatalf("legacy key changed: %q, %v", standalone, err)
	}
	key.Member = "11111111-1111-4111-8111-111111111111"
	first, err := keyID(key)
	if err != nil {
		t.Fatal(err)
	}
	key.Member = "22222222-2222-4222-8222-222222222222"
	second, err := keyID(key)
	if err != nil || first == second || first == standalone || second == standalone {
		t.Fatalf("member-local keys collide: %q, %q, %v", first, second, err)
	}
	key.Member = "node-a"
	if _, err := keyID(key); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("mutable member name accepted: %v", err)
	}
	instance := testKey
	instance.Member = "11111111-1111-4111-8111-111111111111"
	if _, err := keyID(instance); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("instance identity became member-local: %v", err)
	}
}

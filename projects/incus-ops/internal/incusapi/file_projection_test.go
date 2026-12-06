package incusapi

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
)

func TestFileProjectionVolumeIdentity(t *testing.T) {
	owner := uuid.New()
	sum := sha256.Sum256([]byte("scrape configuration\n"))
	digest := hex.EncodeToString(sum[:])
	name := fileProjectionName(owner, digest)
	if len(name) > 64 {
		t.Fatal("generated name exceeds the Incus volume name limit")
	}

	volume := api.StorageVolume{
		Name: name, Type: "custom", ContentType: "filesystem",
		StorageVolumePut: api.StorageVolumePut{Config: map[string]string{
			fileOwnerKey: owner.String(), fileDigestKey: digest, "security.shifted": "true",
		}},
	}
	if !ownedProjection(volume, owner) {
		t.Fatal("collector did not recognize the unused volume")
	}
	if ownedProjection(volume, uuid.New()) {
		t.Fatal("collector recognized a different controller's volume")
	}
	volume.Config[fileDigestKey] = hex.EncodeToString(make([]byte, sha256.Size))
	if ownedProjection(volume, owner) {
		t.Fatal("collector accepted a name and digest mismatch")
	}
}

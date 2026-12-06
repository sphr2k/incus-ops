package initartifact

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"
)

func TestVerifiedInitArtifact(t *testing.T) {
	binary := []byte("synthetic init fixture")
	checksum := fmt.Sprintf("%x", sha256.Sum256(binary))
	if digest, err := Verify(binary, []byte(checksum+"\n")); err != nil || digest != checksum {
		t.Fatalf("matching payload was rejected: %s %v", digest, err)
	}
	for _, test := range []struct {
		binary []byte
		digest string
	}{
		{nil, checksum},
		{binary, ""},
		{binary, checksum + "\nextra"},
		{[]byte("different bytes"), checksum},
	} {
		if digest, err := Verify(test.binary, []byte(test.digest)); digest != "" || !errors.Is(err, ErrArtifact) {
			t.Fatalf("invalid artifact was accepted: %s %v", digest, err)
		}
	}
}

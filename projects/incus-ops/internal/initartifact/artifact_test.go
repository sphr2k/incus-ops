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
	if err := Verify(binary, []byte(checksum+"\n")); err != nil {
		t.Fatalf("matching payload was rejected: %v", err)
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
		if err := Verify(test.binary, []byte(test.digest)); !errors.Is(err, ErrArtifact) {
			t.Fatalf("invalid artifact was accepted: %v", err)
		}
	}
}

package initartifact

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
)

const (
	RuntimePath = "/ko-app/incus-ops-runtime"
	Path        = "/ko-app/incus-ops-init"
	DigestPath  = Path + ".sha256"
	MaxBytes    = 16 << 20
)

var ErrArtifact = errors.New("release init executable is missing or does not match the packaged digest")

// Verify authenticates the init bytes against metadata inside the same verified
// management image. The digest doubles as the immutable volume filename.
func Verify(binary, digest []byte) (string, error) {
	want := strings.TrimSuffix(string(digest), "\n")
	if len(binary) == 0 || len(binary) > MaxBytes || !matchesDigest(binary, want) {
		return "", ErrArtifact
	}
	return want, nil
}

func matchesDigest(binary []byte, digest string) bool {
	actual := sha256.Sum256(binary)
	return digest == hex.EncodeToString(actual[:])
}

// Read verifies the dedicated OCI payload before the runtime enables binding.
func Read() ([]byte, string, error) {
	digest, err := os.ReadFile(DigestPath)
	if err != nil {
		return nil, "", ErrArtifact
	}
	file, err := os.Open(Path)
	if err != nil {
		return nil, "", ErrArtifact
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return nil, "", ErrArtifact
	}
	binary, err := io.ReadAll(io.LimitReader(file, MaxBytes+1))
	if err != nil {
		return nil, "", ErrArtifact
	}
	sum, err := Verify(binary, digest)
	return binary, sum, err
}

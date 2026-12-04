package gitsource

import (
	"bytes"
	"compress/zlib"
	"crypto"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	githash "github.com/go-git/go-git/v5/plumbing/hash"
)

func TestGitPackLimitsBeforeMaterializingObjects(t *testing.T) {
	buildPack := func(count uint32, contents []byte, declared uint64, objectType plumbing.ObjectType) []byte {
		t.Helper()
		header := make([]byte, 12)
		copy(header, "PACK")
		binary.BigEndian.PutUint32(header[4:], packfile.VersionSupported)
		binary.BigEndian.PutUint32(header[8:], count)
		var packed bytes.Buffer
		_, _ = packed.Write(header)
		if contents != nil {
			first := byte(objectType)<<4 | byte(declared&15)
			declared >>= 4
			for declared != 0 {
				_ = packed.WriteByte(first | 0x80)
				first = byte(declared & 0x7f)
				declared >>= 7
			}
			_ = packed.WriteByte(first)
			if objectType == plumbing.REFDeltaObject {
				_, _ = packed.Write(make([]byte, 20))
			}
			zip := zlib.NewWriter(&packed)
			if _, err := zip.Write(contents); err != nil {
				t.Fatal(err)
			}
			if err := zip.Close(); err != nil {
				t.Fatal(err)
			}
		}
		checksum := githash.New(crypto.SHA1)
		_, _ = checksum.Write(packed.Bytes())
		return checksum.Sum(packed.Bytes())
	}

	validContents := []byte("synthetic pack contents")
	valid := buildPack(1, validContents, uint64(len(validContents)), plumbing.BlobObject)
	if _, err := parsePack(t.Context(), valid); err != nil {
		t.Fatalf("valid Git pack rejected: %v", err)
	}
	badDelta := binary.AppendUvarint([]byte{1}, maxPackObjectBytes+1)
	for _, invalid := range [][]byte{
		buildPack(maxPackObjects+1, nil, 0, plumbing.BlobObject),
		buildPack(1, validContents, maxPackObjectBytes+1, plumbing.BlobObject),
		buildPack(1, badDelta, uint64(len(badDelta)), plumbing.REFDeltaObject),
	} {
		if _, err := parsePack(t.Context(), invalid); !errors.Is(err, errPackLimits) {
			t.Fatalf("pack exceeded allocation budget, got %v", err)
		}
	}
	for _, invalid := range [][]byte{valid[:len(valid)-20], append(bytes.Clone(valid), 0)} {
		if _, err := parsePack(t.Context(), invalid); err == nil {
			t.Fatal("pack missing a valid checksum trailer was accepted")
		}
	}
}

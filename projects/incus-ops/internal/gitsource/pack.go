package gitsource

import (
	"bytes"
	"context"
	"crypto"
	"encoding/binary"
	"errors"
	"io"

	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	githash "github.com/go-git/go-git/v5/plumbing/hash"
	"github.com/go-git/go-git/v5/storage/memory"
)

const (
	maxPackObjects     = 32768
	maxPackObjectBytes = 8 << 20
	maxExpandedBytes   = 64 << 20
)

var errPackLimits = errors.New("downloaded Git pack exceeds resource limits")

func parsePack(ctx context.Context, data []byte) (*memory.Storage, error) {
	stream := &packReader{Reader: bytes.NewReader(data), ctx: ctx}
	if err := checkPack(stream, data); err != nil {
		return nil, err
	}
	if _, err := stream.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	store := memory.NewStorage()
	parser, err := packfile.NewParserWithStorage(packfile.NewScanner(stream), store)
	if err != nil {
		return nil, err
	}
	if _, err := parser.Parse(); err != nil {
		return nil, err
	}
	return store, ctx.Err()
}

// Inspect expansion sizes before the library materializes any objects or
// applies deltas. Compressed HTTP size alone does not bound these allocations.
func checkPack(stream *packReader, data []byte) error {
	scanner := packfile.NewScanner(stream)
	_, count, err := scanner.Header()
	if err != nil {
		return err
	}
	if count > maxPackObjects {
		return errPackLimits
	}
	var expanded int64
	for range count {
		if err := stream.ctx.Err(); err != nil {
			return err
		}
		entry, err := scanner.NextObjectHeader()
		if err != nil {
			return err
		}
		if entry.Length < 0 || entry.Length > maxPackObjectBytes || expanded+entry.Length > maxExpandedBytes {
			return errPackLimits
		}
		var prefix deltaPrefix
		sink := io.Discard
		if entry.Type.IsDelta() {
			sink = &prefix
		}
		n, _, err := scanner.NextObject(sink)
		if err != nil {
			return err
		}
		if n != entry.Length {
			return errors.New("invalid inflated size of Git pack object")
		}
		expanded += n
		if entry.Type.IsDelta() {
			result, err := prefix.resultSize()
			if err != nil {
				return err
			}
			expanded += result
			if expanded > maxExpandedBytes {
				return errPackLimits
			}
		}
	}
	checksum, err := scanner.Checksum()
	if err != nil {
		return err
	}
	// The trailer must follow the final object and there cannot be trailing data.
	hash := githash.New(crypto.SHA1)
	trailerOffset := len(data) - len(checksum)
	if trailerOffset < 0 || !bytes.Equal(checksum[:], data[trailerOffset:]) {
		return errors.New("invalid checksum trailer on Git pack")
	}
	_, _ = hash.Write(data[:trailerOffset])
	if !bytes.Equal(checksum[:], hash.Sum(nil)) {
		return errors.New("unexpected trailing data in Git pack")
	}
	return stream.ctx.Err()
}

type deltaPrefix struct {
	data [2 * binary.MaxVarintLen64]byte
	size int
}

func (prefix *deltaPrefix) Write(data []byte) (int, error) {
	prefix.size += copy(prefix.data[prefix.size:], data)
	return len(data), nil
}

func (prefix deltaPrefix) resultSize() (int64, error) {
	base, first := binary.Uvarint(prefix.data[:prefix.size])
	if first <= 0 {
		return 0, errors.New("invalid Git delta base size")
	}
	result, second := binary.Uvarint(prefix.data[first:prefix.size])
	if second <= 0 || base > maxPackObjectBytes || result > maxPackObjectBytes {
		return 0, errPackLimits
	}
	return int64(result), nil
}

type packReader struct {
	*bytes.Reader
	ctx context.Context
}

func (stream *packReader) Read(data []byte) (int, error) {
	if err := stream.ctx.Err(); err != nil {
		return 0, err
	}
	return stream.Reader.Read(data)
}

func (stream *packReader) Seek(offset int64, origin int) (int64, error) {
	if err := stream.ctx.Err(); err != nil {
		return 0, err
	}
	return stream.Reader.Seek(offset, origin)
}

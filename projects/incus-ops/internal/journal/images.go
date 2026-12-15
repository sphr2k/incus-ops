package journal

import "context"

// StagedImage obtains the last verified native fingerprint for an immutable
// image source. The key must distinguish source type and include its scope.
func (j *Journal) StagedImage(ctx context.Context, source Digest) (Digest, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return "", err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return "", err
	}
	return h.Images[source], nil
}

func (j *Journal) RecordStagedImage(ctx context.Context, rev Revision, source, fingerprint Digest) error {
	if !source.valid() || !fingerprint.valid() {
		return ErrUnsafe
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.modify(ctx, newDocument(headerID, document{}), func(doc *document) error {
		h := doc.Header
		if h == nil {
			return ErrWrongJournal
		}
		if h.Active != rev {
			return ErrStale
		}
		if h.Images == nil {
			h.Images = make(map[Digest]Digest)
		}
		h.Images[source] = fingerprint
		return nil
	})
}

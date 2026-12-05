package journal

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// DiskImport identifies the same immutable native upload across revisions
// and process restarts. The source key includes the effective image project.
type DiskImport struct {
	Fingerprint Digest
	Operation   uuid.UUID
}

func (j *Journal) PendingDiskImport(ctx context.Context, source Digest) (DiskImport, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return DiskImport{}, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return DiskImport{}, err
	}
	return h.DiskImports[source], nil
}

// ReserveDiskImport durably records the postcondition before any upload.
func (j *Journal) ReserveDiskImport(ctx context.Context, rev Revision, source, fingerprint Digest) error {
	if !source.valid() || !fingerprint.valid() {
		return ErrUnsafe
	}
	return j.modifyDiskImport(ctx, rev, source, func(h *header, current DiskImport) error {
		if current.Fingerprint != "" && current.Fingerprint != fingerprint {
			return ErrUncertain
		}
		if h.DiskImports == nil {
			h.DiskImports = make(map[Digest]DiskImport)
		}
		current.Fingerprint = fingerprint
		h.DiskImports[source] = current
		return nil
	})
}

// SubmitDiskImport holds the activation fence across authorization and dispatch.
func (j *Journal) SubmitDiskImport(ctx context.Context, rev Revision, source, fingerprint Digest,
	call func(context.Context) (uuid.UUID, error),
) (uuid.UUID, error) {
	if call == nil {
		return uuid.Nil, ErrUnsafe
	}
	j.fence.RLock()
	defer j.fence.RUnlock()
	if err := j.ReserveDiskImport(ctx, rev, source, fingerprint); err != nil {
		return uuid.Nil, err
	}
	id, err := call(ctx)
	if id == uuid.Nil {
		if errors.Is(err, ErrNotSubmitted) {
			return uuid.Nil, err
		}
		return uuid.Nil, ErrUncertain
	}
	recordErr := j.modifyDiskImport(context.WithoutCancel(ctx), rev, source, func(h *header, current DiskImport) error {
		if current.Fingerprint != fingerprint {
			return ErrUncertain
		}
		current.Operation = id
		h.DiskImports[source] = current
		return nil
	})
	if err != nil {
		return id, errors.Join(ErrUncertain, recordErr)
	}
	return id, recordErr
}

// ConfirmDiskImport records the verified readback and clears the intent atomically.
func (j *Journal) ConfirmDiskImport(ctx context.Context, rev Revision, source, fingerprint Digest) error {
	return j.modifyDiskImport(ctx, rev, source, func(h *header, current DiskImport) error {
		if current.Fingerprint == "" || current.Fingerprint != fingerprint {
			return ErrUncertain
		}
		if h.Images == nil {
			h.Images = make(map[Digest]Digest)
		}
		h.Images[source] = fingerprint
		delete(h.DiskImports, source)
		return nil
	})
}

func (j *Journal) modifyDiskImport(ctx context.Context, rev Revision, source Digest, change func(*header, DiskImport) error) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.modify(ctx, newDocument(headerID, document{}), func(doc *document) error {
		h := doc.Header
		if h == nil {
			return ErrWrongJournal
		}
		if h.Active != rev || rev.Generation == 0 {
			return ErrStale
		}
		return change(h, h.DiskImports[source])
	})
}

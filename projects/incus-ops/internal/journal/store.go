package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/resource/meta/spec"
	"github.com/cosi-project/runtime/pkg/resource/protobuf"
	"github.com/cosi-project/runtime/pkg/resource/typed"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/store"
	"github.com/cosi-project/runtime/pkg/state/impl/store/bolt"
	"github.com/google/uuid"
	"go.etcd.io/bbolt"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/ownership"
)

const namespace = "journal"
const entryType = "OperationJournalEntries.incus-ops.io"
const headerID = "header"
const schema = 1

type header struct {
	MemberPolicies map[uuid.UUID]PolicyPublication `json:",omitempty"`
	// BrokerPins are the pinned control certificates of member brokers.
	BrokerPins map[uuid.UUID]BrokerPin `json:",omitempty"`
	Enrollment map[string]uuid.UUID    `json:",omitempty"`
	// OriginalMember is the enrollment that inherited a migrated standalone
	// journal, including its broker policy and management grants.
	OriginalMember        uuid.UUID     `json:",omitzero"`
	PruneEnabled          bool          `json:",omitempty"`
	PruneTargets          []PruneTarget `json:",omitempty"`
	Schema                int
	Binding               Binding
	Active                Revision
	Retired               []string
	SnapshotSize          int                       `json:",omitempty"`
	Snapshot              json.RawMessage           `json:",omitempty"`
	RefreshClaims         map[string]RefreshClaim   `json:",omitempty"`
	Policy                *PolicyPublication        `json:",omitempty"`
	Bound                 []manifest.Identity       `json:",omitempty"`
	Images                map[Digest]Digest         `json:",omitempty"`
	DiskImports           map[Digest]DiskImport     `json:",omitempty"`
	InheritedCertificates *InheritedCertificateRuns `json:",omitempty"`
}

type document struct {
	Header *header `json:",omitempty"`
	Entry  *Entry  `json:",omitempty"`
}

type extension struct{}

func (extension) ResourceDefinition() spec.ResourceDefinitionSpec {
	return spec.ResourceDefinitionSpec{Type: entryType, DefaultNamespace: namespace}
}

type entryResource = typed.Resource[document, extension]

var registerStore = sync.OnceValue(func() error {
	return protobuf.RegisterResource(entryType, &entryResource{})
})

func entryPointer(id string) resource.Metadata {
	return resource.NewMetadata(namespace, entryType, id, resource.VersionUndefined)
}

func newDocument(id string, data document) *entryResource {
	return typed.NewResource[document, extension](entryPointer(id), data)
}

func (d document) DeepCopy() document {
	var copy document
	if d.Header != nil {
		c := *d.Header
		c.MemberPolicies = maps.Clone(c.MemberPolicies)
		for id, p := range c.MemberPolicies {
			p.Data = slices.Clone(p.Data)
			c.MemberPolicies[id] = p
		}
		c.Enrollment = maps.Clone(c.Enrollment)
		c.BrokerPins = maps.Clone(c.BrokerPins)
		c.Retired = slices.Clone(c.Retired)
		c.Snapshot = slices.Clone(c.Snapshot)
		c.PruneTargets = slices.Clone(c.PruneTargets)
		c.Bound = slices.Clone(c.Bound)
		c.Images = maps.Clone(c.Images)
		c.DiskImports = maps.Clone(c.DiskImports)
		c.RefreshClaims = maps.Clone(c.RefreshClaims)
		c.InheritedCertificates = c.InheritedCertificates.clone()
		if c.Policy != nil {
			p := *c.Policy
			p.Data = slices.Clone(p.Data)
			c.Policy = &p
		}
		copy.Header = &c
	}
	if d.Entry != nil {
		c := *d.Entry
		c.RetiredIntents = slices.Clone(c.RetiredIntents)
		if c.Pending != nil {
			op := *c.Pending
			op.OwnedFields = slices.Clone(op.OwnedFields)
			c.Pending = &op
		}
		if c.Applied != nil {
			r := *c.Applied
			r.OwnedFields = slices.Clone(r.OwnedFields)
			c.Applied = &r
		}
		if c.Launch != nil {
			launch := *c.Launch
			c.Launch = &launch
		}
		if c.CertificateApplication != nil {
			application := *c.CertificateApplication
			application.Generations = application.Generations.Clone()
			c.CertificateApplication = &application
		}
		copy.Entry = &c
	}
	return copy
}

func (d *document) MarshalProto() ([]byte, error) {
	encoded, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	return protobuf.ProtoMarshal(wrapperspb.Bytes(encoded))
}

func (d *document) UnmarshalProto(data []byte) error {
	var payload wrapperspb.BytesValue
	if err := protobuf.ProtoUnmarshal(data, &payload); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(payload.Value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(d); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return ErrWrongJournal
	}
	if (d.Header == nil) == (d.Entry == nil) {
		return ErrWrongJournal
	}
	return nil
}

// Journal uses a private COSI state so observed runtime objects stay ephemeral.
// The revision fence spans durable intent admission and the API submission.
type Journal struct {
	memberPolicyLocks sync.Map // uuid.UUID -> *sync.Mutex, only enrolled members
	enrollment        map[string]uuid.UUID
	state             state.State
	store             *bolt.BackingStore
	binding           Binding
	fence             sync.RWMutex
	mu                sync.Mutex
	closed            bool
	faulted           bool
	inFlight          map[uuid.UUID]bool
}

// Initialize explicitly creates a new journal. A missing file on normal open
// is a recovery condition, not permission to start with empty ownership.
func Initialize(ctx context.Context, path string, binding Binding) (*Journal, error) {
	return openJournal(ctx, path, binding, true, nil)
}

func Open(ctx context.Context, path string, binding Binding) (*Journal, error) {
	return openJournal(ctx, path, binding, false, nil)
}

func openJournal(ctx context.Context, path string, binding Binding, create bool, enrollment map[string]uuid.UUID) (*Journal, error) {
	if binding.Controller == uuid.Nil || binding.Server == uuid.Nil || binding.Source == uuid.Nil {
		return nil, ErrWrongJournal
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := registerStore(); err != nil {
		return nil, ErrUnavailable
	}
	st, backing, err := openState(path, create)
	if err != nil {
		return nil, err
	}
	j := &Journal{enrollment: enrollment, state: st, store: backing, binding: binding, inFlight: make(map[uuid.UUID]bool)}
	if create {
		initial := newDocument(headerID, document{Header: &header{Schema: schema, Binding: binding, Enrollment: enrollment}})
		if err := st.Create(ctx, initial); err != nil {
			_ = backing.Close()
			return nil, ErrUnavailable
		}
	}
	if err := j.validate(ctx); err != nil {
		_ = backing.Close()
		return nil, err
	}
	return j, nil
}

func openState(path string, create bool) (state.State, *bolt.BackingStore, error) {
	backing, err := bolt.NewBackingStore(func() (*bbolt.DB, error) {
		return bbolt.Open(path, 0o600, &bbolt.Options{
			Timeout: 250 * time.Millisecond,
			OpenFile: func(path string, flags int, perm os.FileMode) (*os.File, error) {
				if create {
					return os.OpenFile(path, flags|os.O_CREATE|os.O_EXCL, perm)
				}
				return openExisting(path, flags)
			},
		})
	}, store.ProtobufMarshaler{})
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	return state.WrapCore(inmem.NewStateWithOptions(inmem.WithBackingStore(backing))), backing, nil
}

func openExisting(path string, flags int) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Mode().Perm()&0o077 != 0 {
		return nil, ErrUnavailable
	}
	file, err := os.OpenFile(path, flags&^os.O_CREATE, 0)
	if err != nil {
		return nil, err
	}
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) || actual.Mode().Perm()&0o077 != 0 {
		_ = file.Close()
		return nil, ErrUnavailable
	}
	return file, nil
}

func (j *Journal) validate(ctx context.Context) error {
	meta, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	if meta.OriginalMember != uuid.Nil {
		if _, ok := j.EnrolledMember(meta.OriginalMember); !ok || meta.Policy != nil {
			return ErrWrongJournal
		}
	}
	if !maps.Equal(meta.Enrollment, j.enrollment) || meta.Binding != j.binding || meta.Schema != schema ||
		(meta.Active.Generation == 0 && (meta.Active.Commit != "" || len(meta.Retired) != 0)) ||
		(meta.Active.Generation != 0 && (!commitPattern.MatchString(meta.Active.Commit) ||
			meta.Active.Generation != uint64(len(meta.Retired))+1)) {
		return ErrWrongJournal
	}
	for source, native := range meta.Images {
		if !source.valid() || !native.valid() {
			return ErrWrongJournal
		}
	}
	for source, pending := range meta.DiskImports {
		if !source.valid() || !pending.Fingerprint.valid() {
			return ErrWrongJournal
		}
	}
	if len(meta.Snapshot) != 0 {
		set, err := j.DecodeSnapshot(meta.Snapshot)
		if err != nil || meta.Active.Generation == 0 || meta.SnapshotSize != len(set.Instances)+len(set.StorageVolumes) {
			return ErrWrongJournal
		}
	}
	if err := j.validateMemberPolicies(meta); err != nil {
		return err
	}
	if err := validatePolicyHeader(meta); err != nil {
		return err
	}
	seen := map[string]bool{meta.Active.Commit: true}
	for _, commit := range meta.Retired {
		if !commitPattern.MatchString(commit) || seen[commit] {
			return ErrWrongJournal
		}
		seen[commit] = true
	}
	entries, err := j.readEntries(ctx)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Launch != nil && !entry.Launch.valid(entry.Key, entry.Applied) {
			return ErrWrongJournal
		}
		for _, retired := range entry.RetiredIntents {
			if !j.validOperationMember(entry.Key, retired.Member) {
				return ErrWrongJournal
			}
		}
		if entry.RebuildCleanup != (RebuildCleanup{}) && ((!entry.RebuildCleanup.Previous.valid() || !entry.RebuildCleanup.Current.valid()) || entry.Key.Kind != manifest.InstanceKind || entry.Applied == nil) {
			return ErrWrongJournal
		}
		if pending := entry.Pending; pending != nil {
			if pending.OCIConfigRepair && (pending.Action != Update || entry.RebuildCleanup == (RebuildCleanup{}) || pending.RevokeBinding) {
				return ErrWrongJournal
			}
			switch pending.Phase {
			case Prepared, Submitting, Submitted, Uncertain, Verified:
			default:
				return ErrWrongJournal
			}
			if !j.validOperationMember(entry.Key, pending.Member) || pending.ID == uuid.Nil || !validNativeUUID(entry.Key, pending.NativeUUID) ||
				!validVolumeCreatedAt(entry.Key, pending.VolumeCreatedAt) || !validImageEvidence(entry.Key, pending.Action, pending.BaseImage, pending.RebuildFrom) || !j.validRecord(meta, entry.Key, pending.Revision, pending.Marker,
				pending.Postcondition, pending.Lifecycle, pending.OwnedFields) {
				return ErrWrongJournal
			}
		}
		if applied := entry.Applied; applied != nil && (!j.validOperationMember(entry.Key, applied.Member) || applied.ID == uuid.Nil || !validNativeUUID(entry.Key, applied.NativeUUID) ||
			!validVolumeCreatedAt(entry.Key, applied.VolumeCreatedAt) || !j.validRecord(meta, entry.Key, applied.Revision, applied.Marker,
			applied.Postcondition, applied.Lifecycle, applied.OwnedFields)) {
			return ErrWrongJournal
		}
	}
	return nil
}

func (j *Journal) validRecord(meta *header, key manifest.Identity, revision Revision, marker Marker,
	postcondition Digest, lifecycle Lifecycle, fields []ownership.Field,
) bool {
	if revision.Generation == 0 || revision.Generation > meta.Active.Generation ||
		marker.Controller != j.binding.Controller || marker.Source != j.binding.Source || marker.Resource == uuid.Nil ||
		!marker.Desired.valid() || !postcondition.valid() || !validLifecycle(key, lifecycle) {
		return false
	}
	commit := meta.Active.Commit
	if revision.Generation != meta.Active.Generation {
		commit = meta.Retired[revision.Generation-1]
	}
	_, err := ownership.CanonicalFields(key, fields)
	return revision.Commit == commit && err == nil
}

// List includes pending and retained records even after the corresponding
// manifest disappears. Recovery is driven by the journal as well as Git.
func (j *Journal) List(ctx context.Context) ([]Entry, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return nil, err
	}
	return j.readEntries(ctx)
}

func (j *Journal) readEntries(ctx context.Context) ([]Entry, error) {
	items, err := j.state.List(ctx, entryPointer(""))
	if err != nil {
		return nil, ErrUnavailable
	}
	entries := make([]Entry, 0, len(items.Items))
	for _, item := range items.Items {
		doc, ok := item.(*entryResource)
		if !ok {
			return nil, ErrWrongJournal
		}
		if item.Metadata().ID() == headerID {
			continue
		}
		entry := doc.TypedSpec().Entry
		if entry == nil {
			return nil, ErrWrongJournal
		}
		id, err := j.entryKeyID(entry.Key)
		if err != nil || id != item.Metadata().ID() {
			return nil, ErrWrongJournal
		}
		entries = append(entries, *entry)
	}
	return entries, nil
}

func (j *Journal) Close() error {
	j.fence.Lock()
	defer j.fence.Unlock()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return nil
	}
	j.closed = true
	return j.store.Close()
}

func (j *Journal) readHeader(ctx context.Context) (*header, error) {
	doc, err := j.state.Get(ctx, entryPointer(headerID))
	if err != nil {
		return nil, ErrUnavailable
	}
	meta, ok := doc.(*entryResource)
	if !ok || meta.TypedSpec().Header == nil {
		return nil, ErrWrongJournal
	}
	return meta.TypedSpec().Header, nil
}

func (j *Journal) Active(ctx context.Context) (Revision, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return Revision{}, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return Revision{}, err
	}
	return h.Active, nil
}

// ActiveSnapshot reads the revision and its normalized desired state together.
// A legacy journal can have an active revision without a stored snapshot.
func (j *Journal) ActiveSnapshot(ctx context.Context) (Revision, json.RawMessage, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return Revision{}, nil, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return Revision{}, nil, err
	}
	return h.Active, slices.Clone(h.Snapshot), nil
}

// Activate accepts an already validated Git snapshot using compare-and-swap
// on the previously accepted generation. Git ancestry is checked by the source.
func (j *Journal) Activate(ctx context.Context, previous Revision, commit string) (Revision, error) {
	return j.activate(ctx, previous, commit, 0, nil, nil, false)
}

// ActivateSnapshot records the manifest count with the active commit so the
// runtime can reject a sudden shrink even after a restart.
func (j *Journal) ActivateSnapshot(ctx context.Context, previous Revision, commit string, count int) (Revision, error) {
	if count <= 0 {
		return Revision{}, ErrUnsafe
	}
	return j.activate(ctx, previous, commit, count, nil, nil, false)
}

// ActivateSnapshotWithBindings records launch protection in the same commit
// that accepts the source. Removing the manifest cannot reopen ordinary power.
func (j *Journal) ActivateSnapshotWithBindings(ctx context.Context, previous Revision, commit string,
	count int, bindings []manifest.Identity,
) (Revision, error) {
	if count <= 0 {
		return Revision{}, ErrUnsafe
	}
	return j.activate(ctx, previous, commit, count, bindings, nil, false)
}

// ActivateDesiredSnapshot persists the validated desired state with its commit
// and the launch protection for that revision in one journal transaction.
func (j *Journal) ActivateDesiredSnapshot(ctx context.Context, previous Revision, commit string,
	set manifest.Set, bindings []manifest.Identity,
) (Revision, error) {
	data, count, err := j.desiredSnapshot(set)
	if err != nil {
		return Revision{}, err
	}
	return j.activate(ctx, previous, commit, count, bindings, data, false)
}

// ActivateIncludedSnapshot accepts source-discovery evidence, retaining the
// existing revision, binding and placement fences. The number of admitted
// declarations is not evidence that the source directory is complete.
func (j *Journal) ActivateIncludedSnapshot(ctx context.Context, previous Revision, commit string,
	set manifest.Set, bindings []manifest.Identity,
) (Revision, error) {
	data, count, err := j.desiredSnapshot(set)
	if err != nil {
		return Revision{}, err
	}
	return j.activate(ctx, previous, commit, count, bindings, data, true)
}

// CheckDesiredSnapshot applies the activation rules without changing the
// journal. It lets an offline handoff reject a candidate before cutting over.
func (j *Journal) CheckDesiredSnapshot(ctx context.Context, previous Revision, commit string,
	set manifest.Set, bindings []manifest.Identity,
) error {
	data, count, err := j.desiredSnapshot(set)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	return j.checkSnapshotActivation(h, previous, commit, count, bindings, data, false)
}

func (j *Journal) desiredSnapshot(set manifest.Set) (json.RawMessage, int, error) {
	count := len(set.Instances) + len(set.StorageVolumes)
	if count == 0 && !set.Inclusion.Partial() && (set.IncusOps == nil || set.IncusOps.APIVersion != manifest.LifecycleVersion) {
		return nil, 0, ErrUnsafe
	}
	var data json.RawMessage
	var err error
	if j.enrollment != nil {
		if set.PruneEnabled() {
			return nil, 0, ErrUnsafe
		}
		data, err = manifest.EncodeClusterSnapshot(set, j.memberNames())
	} else {
		data, err = manifest.EncodeSnapshot(set)
	}
	if err != nil {
		return nil, 0, ErrUnsafe
	}
	return data, count, nil
}

func checkActivation(h *header, previous Revision, commit string, count int, bindings []manifest.Identity, snapshot json.RawMessage, included bool) error {
	if !commitPattern.MatchString(commit) {
		return ErrUnsafe
	}
	if h == nil {
		return ErrWrongJournal
	}
	if h.Active != previous {
		return ErrStale
	}
	for _, key := range bindings {
		if !validPolicyTarget(key) {
			return ErrUnsafe
		}
	}
	if h.Active.Commit == commit {
		if len(snapshot) > 0 && len(h.Snapshot) > 0 && !manifest.SameSnapshot(h.Snapshot, snapshot) ||
			count > 0 && h.SnapshotSize != 0 && h.SnapshotSize != count {
			return ErrWrongJournal
		}
		return nil
	}
	if !included && count > 0 && count < h.SnapshotSize-count {
		set, err := manifest.DecodeSnapshot(snapshot)
		if err != nil || set.IncusOps == nil || set.IncusOps.APIVersion != manifest.LifecycleVersion {
			return ErrSnapshotShrink
		}
	}
	if slices.Contains(h.Retired, commit) || h.Active.Generation == ^uint64(0) {
		return ErrRegression
	}
	return nil
}

func (j *Journal) activate(ctx context.Context, previous Revision, commit string, count int,
	bindings []manifest.Identity, snapshot json.RawMessage, included bool,
) (Revision, error) {
	if !commitPattern.MatchString(commit) {
		return Revision{}, ErrUnsafe
	}
	j.fence.Lock()
	defer j.fence.Unlock()
	j.mu.Lock()
	defer j.mu.Unlock()
	var revision Revision
	err := j.modify(ctx, newDocument(headerID, document{}), func(doc *document) error {
		h := doc.Header
		if err := j.checkSnapshotActivation(h, previous, commit, count, bindings, snapshot, included); err != nil {
			return err
		}
		for _, key := range bindings {
			if !slices.Contains(h.Bound, key) {
				h.Bound = append(h.Bound, key)
			}
		}
		if h.Active.Commit == commit {
			if len(snapshot) > 0 {
				h.Snapshot = snapshot
			}
			if count > 0 || included {
				h.SnapshotSize = count
			}
			revision = previous
			return nil
		}
		if h.Active.Commit != "" {
			h.Retired = append(h.Retired, h.Active.Commit)
		}
		// Previous-snapshot prune targets from older releases carry no
		// evidence that their nominated policy was ever applied.
		h.PruneEnabled, h.PruneTargets = false, nil
		h.Active = Revision{commit, h.Active.Generation + 1}
		h.SnapshotSize = count
		h.Snapshot = snapshot
		revision = h.Active
		return nil
	})
	return revision, err
}

func (j *Journal) Get(ctx context.Context, key manifest.Identity) (Entry, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return Entry{}, err
	}
	return j.readEntry(ctx, key)
}

func (j *Journal) readEntry(ctx context.Context, key manifest.Identity) (Entry, error) {
	id, err := j.entryKeyID(key)
	if err != nil {
		return Entry{}, err
	}
	doc, err := j.state.Get(ctx, entryPointer(id))
	if state.IsNotFoundError(err) {
		return Entry{Key: key}, nil
	}
	if err != nil {
		return Entry{}, ErrUnavailable
	}
	return *doc.(*entryResource).TypedSpec().Entry, nil
}

func (j *Journal) checkActive(ctx context.Context, expected Revision) error {
	h, err := j.readHeader(ctx)
	if err != nil {
		return err
	}
	if h.Active.Generation == 0 || h.Active != expected {
		return ErrStale
	}
	return nil
}

func (j *Journal) ready(ctx context.Context) error {
	if j.closed || j.faulted {
		return ErrUnavailable
	}
	return ctx.Err()
}

// modify requires mu. A backing-store error faults this handle so later
// submissions cannot proceed against an uncertain on-disk state.
func (j *Journal) modify(ctx context.Context, empty *entryResource, edit func(*document) error) error {
	if err := j.ready(ctx); err != nil {
		return err
	}
	var rejected error
	err := j.state.Modify(ctx, empty, func(current resource.Resource) error {
		rejected = edit(current.(*entryResource).TypedSpec())
		return rejected
	})
	if err != nil && rejected == nil {
		j.faulted = true
		return ErrUnavailable
	}
	return err
}

func validNativeUUID(key manifest.Identity, value string) bool {
	if value == "" {
		return true
	}
	id, err := uuid.Parse(value)
	return key.Kind == manifest.InstanceKind && err == nil && id != uuid.Nil && value == id.String()
}

func validVolumeCreatedAt(key manifest.Identity, value string) bool {
	if value == "" {
		return true
	}
	created, err := time.Parse(time.RFC3339Nano, value)
	return key.Kind == manifest.StorageVolumeKind && err == nil && !created.IsZero() &&
		created.UTC().Format(time.RFC3339Nano) == value
}

// VerifyBinding validates the whole journal under binding and the member
// enrollment it records, without changing it.
func VerifyBinding(ctx context.Context, path string, binding Binding) error {
	h, err := readRawHeader(ctx, path)
	if err != nil {
		return err
	}
	j, err := openJournal(ctx, path, binding, false, h.Enrollment)
	if err != nil {
		return err
	}
	return j.Close()
}

// MigrateServerBinding switches a journal from one server identity to
// another. A journal already bound to the new identity is left unchanged.
// Otherwise the whole journal must validate under the old binding first.
// Entries, revisions, snapshots and the member enrollment are kept; only the
// header binding changes.
func MigrateServerBinding(ctx context.Context, path string, from, to Binding) error {
	if from.Server == to.Server || from.Controller != to.Controller || from.Source != to.Source ||
		to.Server == uuid.Nil {
		return ErrUnsafe
	}
	h, err := readRawHeader(ctx, path)
	if err != nil {
		return err
	}
	if h.Binding == to {
		return nil
	}
	j, err := openJournal(ctx, path, from, false, h.Enrollment)
	if err != nil {
		return err
	}
	j.fence.Lock()
	j.mu.Lock()
	err = j.modify(ctx, newDocument(headerID, document{}), func(doc *document) error {
		if doc.Header == nil || doc.Header.Binding != from {
			return ErrWrongJournal
		}
		doc.Header.Binding = to
		return nil
	})
	j.mu.Unlock()
	j.fence.Unlock()
	if closeErr := j.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return VerifyBinding(ctx, path, to)
}

package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/reconcile"
)

var (
	// errMemberUnavailable defers the work of one member that is offline or
	// did not answer. Work on the other members continues.
	errMemberUnavailable = errors.New("cluster member is unavailable")
	// errMemberRejected refuses work for a member that is not enrolled, is
	// missing or replaced, answers as another member, or fails its
	// inventory check. Waiting does not fix it.
	errMemberRejected = errors.New("cluster member is rejected")
	// errMemberLaunch holds a secret-bound workload on a member other than
	// the original one that has no member broker of this reconciler.
	errMemberLaunch = errors.New("secret-bound launch on this member is unavailable")
	// errMemberImage holds a workload on a member other than the original
	// one whose image needs the original member's import worker or broker.
	errMemberImage = errors.New("image staging on this member is unavailable")
)

// memberWriters reaches each enrolled member with its own writer.
type memberWriters interface {
	ForMember(ctx context.Context, name string) (*incusapi.Writer, error)
}

// memberDispatch routes native work to the member a node is placed on or a
// journal record was pinned to. It never substitutes another member.
type memberDispatch struct {
	cluster memberWriters
	// members are the enrollments by enrollment ID.
	members map[string]manifest.MemberEnrollment
	// pools are the approved local pools by member name.
	pools map[string][]string
	// original is the member that inherited the standalone deployment: its
	// broker, launch volumes and management roles. Zero without one.
	original manifest.MemberEnrollment

	now      func() time.Time
	mu       sync.Mutex
	verified map[string]verifiedWriter
}

// memberRecordTTL is how long a verified member writer is reused before the
// member record is read again. It bounds the cluster reads to one per member
// per interval instead of one per node. A member that goes offline or is
// replaced within it is noticed at the next read, and every write still runs
// its own placement preflight on the member.
const memberRecordTTL = 5 * time.Second

// verifiedWriter is a member's writer whose inventory check passed, and when
// its member record was last read.
type verifiedWriter struct {
	writer *incusapi.Writer
	at     time.Time
}

func newMemberDispatch(cluster memberWriters, cfg *ClusterConfig) *memberDispatch {
	d := &memberDispatch{cluster: cluster, members: make(map[string]manifest.MemberEnrollment, len(cfg.Members)),
		pools: make(map[string][]string, len(cfg.Members)), now: time.Now, verified: make(map[string]verifiedWriter)}
	for _, member := range cfg.Members {
		enrollment := manifest.MemberEnrollment{Name: member.Name, ID: member.Enrollment}
		d.members[member.Enrollment.String()] = enrollment
		d.pools[member.Name] = member.Pools
		if member.Name == cfg.StandaloneMember {
			d.original = enrollment
		}
	}
	return d
}

// writer returns the writer of the enrolled member with enrollment ID id.
// Once its verification is older than memberRecordTTL, the member is read
// again through the cluster, so a member that went offline defers and one
// that was replaced is rejected. A member's first writer, and any new one
// after a reconnect, must pass the inventory check a single-member runtime
// runs at startup. A failed read defers; only a real mismatch rejects.
func (d *memberDispatch) writer(ctx context.Context, id string) (*incusapi.Writer, manifest.MemberEnrollment, error) {
	member, enrolled := d.members[id]
	if !enrolled {
		return nil, manifest.MemberEnrollment{}, errMemberRejected
	}
	d.mu.Lock()
	cached, known := d.verified[member.Name]
	d.mu.Unlock()
	if known && d.now().Sub(cached.at) < memberRecordTTL {
		return cached.writer, member, nil
	}
	w, err := d.cluster.ForMember(ctx, member.Name)
	if err != nil {
		return nil, member, memberError(err)
	}
	if !known || cached.writer != w {
		if err := w.CheckMemberInventory(ctx, d.pools[member.Name]); err != nil {
			return nil, member, memberError(err)
		}
	}
	d.mu.Lock()
	d.verified[member.Name] = verifiedWriter{writer: w, at: d.now()}
	d.mu.Unlock()
	return w, member, nil
}

// check verifies the original member at startup, which hosts the
// reconciler, its broker, launch volumes and management roles; its failure
// stops startup, and a transient one is retried by the caller. Every other
// member is tried once without consequence for startup: a member that is
// offline, fails its inventory check or was replaced only holds its own
// nodes, with their own reason, and is verified again when they are next
// reconciled.
func (d *memberDispatch) check(ctx context.Context) error {
	if d.original.ID != uuid.Nil {
		if _, _, err := d.writer(ctx, d.original.ID.String()); err != nil {
			return fmt.Errorf("original cluster member %s: %w", d.original.Name, err)
		}
	}
	for id, member := range d.members {
		if !d.isOriginal(member) {
			_, _, _ = d.writer(ctx, id)
		}
	}
	return nil
}

// memberError maps a cluster or inventory failure: a mismatch (missing,
// replaced or impostor member, a pool or project out of scope) and a closed
// cluster reject; a member that did not answer, or any read that failed,
// defers.
func memberError(err error) error {
	if errors.Is(err, incusapi.ErrClusterMember) || errors.Is(err, incusapi.ErrClusterClosed) {
		return errors.Join(errMemberRejected, err)
	}
	return errors.Join(errMemberUnavailable, err)
}

// isOriginal reports whether member is the member that inherited the
// standalone deployment.
func (d *memberDispatch) isOriginal(member manifest.MemberEnrollment) bool {
	return d.original.ID != uuid.Nil && member == d.original
}

// clustered reports whether the queue routes native work by member.
func (q *workQueue) clustered() bool { return q.members != nil }

// writerOn returns the writer for the member with enrollment ID member. A
// standalone queue has its one writer and no members.
func (q *workQueue) writerOn(ctx context.Context, member string) (*incusapi.Writer, error) {
	if q.members == nil {
		if member != "" {
			return nil, errMemberRejected
		}
		if q.native == nil {
			return nil, reconcile.ErrGuard
		}
		return q.native, nil
	}
	w, _, err := q.members.writer(ctx, member)
	return w, err
}

// workerWriter is the writer the image import workers run on: the standalone
// writer, or the original member's, resolved on each use. memberHold keeps
// nodes of other members from reaching the workers until they run per
// member.
func (q *workQueue) workerWriter(ctx context.Context) (*incusapi.Writer, error) {
	if q.members == nil {
		if q.native == nil {
			return nil, reconcile.ErrGuard
		}
		return q.native, nil
	}
	if q.members.original.ID == uuid.Nil {
		return nil, errMemberImage
	}
	w, _, err := q.members.writer(ctx, q.members.original.ID.String())
	return w, err
}

// on binds applier to member. Standalone appliers keep their writer.
func (q *workQueue) on(ctx context.Context, applier *reconcile.Applier, member string) (*reconcile.Applier, error) {
	if q.members == nil || applier == nil {
		return applier, nil
	}
	w, enrolled, err := q.members.writer(ctx, member)
	if err != nil {
		return nil, err
	}
	return applier.OnMember(w, enrolled, q.instanceCoverage), nil
}

// stagerOn binds the binding stager to member when it is an applier.
func (q *workQueue) stagerOn(ctx context.Context, member string) (bindingStager, error) {
	applier, ok := q.stager.(*reconcile.Applier)
	if q.members == nil || !ok {
		return q.stager, nil
	}
	return q.on(ctx, applier, member)
}

// onOriginal reports whether a node may use the original member's launch
// artifacts and broker: always when standalone, else only on that member.
func (q *workQueue) onOriginal(n node) bool {
	if q.members == nil {
		return true
	}
	member, placed := n.Member()
	return placed && q.members.isOriginal(member)
}

// originalMember is onOriginal for an enrollment ID.
func (q *workQueue) originalMember(id string) bool {
	if q.members == nil {
		return true
	}
	member, known := q.members.members[id]
	return known && q.members.isOriginal(member)
}

// recordMember is the member of a journal record, or of its desired node
// while the record has none yet. Empty when standalone or unknown.
func (q *workQueue) recordMember(ctx context.Context, entry journal.Entry) string {
	if member := entryMember(entry); member != "" || q.members == nil {
		return member
	}
	if active, err := readSource(ctx, q.st); err == nil && active.graph != nil {
		if n, desired := active.graph.nodes[nativeID(entry.Key)]; desired {
			return n.memberID()
		}
	}
	return ""
}

// entryMember is the member a journal record belongs to: the key's member for
// a local volume, the pinned operation member for an instance.
func entryMember(entry journal.Entry) string {
	if entry.Key.Kind == manifest.StorageVolumeKind {
		return entry.Key.Member
	}
	return recordedMember(entry)
}

// memberHold names what a node on a non-original member still needs from
// its own member before it can be dispatched, or nil. A bound workload needs
// its member's broker: the reconciler runs one on every enrolled member when
// it holds the internal issuer, and the bound launch then waits for that
// broker's acknowledgment and material, never the original member's.
func (q *workQueue) memberHold(n node) error {
	if q.onOriginal(n) {
		return nil
	}
	if (n.binding != nil || n.bound) && q.brokers.broker(n.memberID()) == nil {
		return errMemberLaunch
	}
	if n.diskImage != nil || (n.instance != nil && n.instance.Spec.RegistryTarget != nil) {
		return errMemberImage
	}
	return nil
}

package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// ErrClusterMigration reports a standalone record that cannot be assigned to
// exactly one enrollment. The journal on disk is left unchanged.
var ErrClusterMigration = errors.New("standalone journal cannot be migrated to cluster mode")

// ErrEnrollmentChanged reports a cluster journal opened with another member
// enrollment. Re-enrollment is not an implicit rebind.
var ErrEnrollmentChanged = fmt.Errorf("%w: the cluster enrollment differs from the one recorded in the journal", ErrWrongJournal)

// ClusterMigration names the enrollment that receives every record of a
// standalone journal. The caller takes Original from explicit configuration;
// the migration never infers it from native state.
type ClusterMigration struct {
	Members  []manifest.MemberEnrollment
	Original string
	// Pools are the approved local pools of the original member. Every
	// standalone volume record and declaration must lie in one of them.
	Pools []string
}

// ClusterMigrationReport summarizes a migration without native identifiers
// or policy contents.
type ClusterMigrationReport struct {
	Member              string
	AlreadyCluster      bool
	Generation          uint64
	Instances           int
	Volumes             int
	PendingIntents      int
	AppliedRecords      int
	RetiredIntents      int
	Launches            int
	SnapshotInstances   int
	SnapshotVolumes     int
	PruneDisabled       bool
	DroppedPruneTargets int
	PolicyMoved         bool
	RefreshClaims       int
	Bound               int
	Images              int
	DiskImports         int
	Problems            []string
}

// Suffixes of the files written next to the journal by a migration.
const (
	clusterMigrationTemp   = ".cluster-migration"
	clusterMigrationBackup = ".standalone"
)

// OpenOrMigrateCluster opens a cluster journal. A standalone journal with the
// same binding is first rewritten in cluster mode and replaces the original
// by an atomic rename. The original stays available as path+".standalone".
// migrated reports whether this call converted the journal.
func OpenOrMigrateCluster(ctx context.Context, path string, binding Binding, migration ClusterMigration) (j *Journal, migrated bool, err error) {
	j, err = OpenCluster(ctx, path, binding, migration.Members)
	if !errors.Is(err, ErrWrongJournal) {
		return j, false, err
	}
	report, err := MigrateToCluster(ctx, path, binding, migration)
	if err != nil {
		return nil, false, err
	}
	j, err = OpenCluster(ctx, path, binding, migration.Members)
	return j, err == nil && !report.AlreadyCluster, err
}

// MigrateToCluster converts a standalone journal in place. It keeps the
// revision fences, native ownership, applied and retirement records,
// incarnations and the broker policy, and assigns them to the original
// member's enrollment. Cluster mode does not prune, so the stored snapshot is
// rewritten with prune disabled. A journal that is already in cluster mode
// for the same enrollment is left unchanged. Any record that does not map to
// exactly one enrollment fails the migration before anything is written.
func MigrateToCluster(ctx context.Context, path string, binding Binding, migration ClusterMigration) (ClusterMigrationReport, error) {
	report := ClusterMigrationReport{Member: migration.Original}
	if _, err := manifest.NewEnrollmentIndex(migration.Members); err != nil {
		return report, errors.Join(ErrUnsafe, err)
	}
	enrollment := make(map[string]uuid.UUID, len(migration.Members))
	for _, member := range migration.Members {
		enrollment[member.Name] = member.ID
	}
	if existing, err := OpenCluster(ctx, path, binding, migration.Members); err == nil {
		report.AlreadyCluster = true
		return report, existing.Close()
	} else if !errors.Is(err, ErrWrongJournal) {
		return report, err
	}
	if err := checkEnrollmentChange(ctx, path, enrollment); err != nil {
		return report, err
	}
	// The source handle holds the database lock until the replacement is in
	// place, so no other process can write the standalone journal meanwhile.
	source, err := Open(ctx, path, binding)
	if err != nil {
		return report, err
	}
	defer func() { _ = source.Close() }()
	h, entries, err := source.export(ctx)
	if err != nil {
		return report, err
	}
	report, err = planClusterMigration(h, entries, migration, enrollment)
	if err != nil {
		return report, err
	}
	temp := path + clusterMigrationTemp
	// A leftover from an interrupted run was never the journal of record.
	if err := os.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, ioError("remove the leftover migration journal", err)
	}
	if err := writeClusterJournal(ctx, temp, binding, enrollment, h, entries); err != nil {
		_ = os.Remove(temp)
		return report, err
	}
	if err := verifyClusterJournal(ctx, temp, binding, migration.Members, h, entries); err != nil {
		_ = os.Remove(temp)
		return report, err
	}
	if err := keepStandalone(path); err != nil {
		_ = os.Remove(temp)
		return report, err
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return report, ioError("replace the journal with its cluster form", err)
	}
	return report, syncDir(filepath.Dir(path))
}

// DryRunClusterMigration migrates a private copy of the journal at input and
// reports the result. It writes nothing next to input and takes the binding
// from the copy; the controller must match.
func DryRunClusterMigration(ctx context.Context, input string, controller uuid.UUID, migration ClusterMigration) (ClusterMigrationReport, error) {
	report := ClusterMigrationReport{Member: migration.Original}
	dir, err := os.MkdirTemp("", "incus-ops-journal-migration-")
	if err != nil {
		return report, ioError("create the dry-run directory", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	copied := filepath.Join(dir, "journal")
	if err := copyFile(input, copied); err != nil {
		return report, err
	}
	h, err := readRawHeader(ctx, copied)
	if err != nil {
		return report, err
	}
	if h.Binding.Controller != controller {
		return report, fmt.Errorf("%w: the journal belongs to another controller", ErrWrongJournal)
	}
	return MigrateToCluster(ctx, copied, h.Binding, migration)
}

// CheckClusterMigration plans the migration of this open standalone journal
// in memory and writes nothing. It then applies the successor's first
// activation, of next, to the migrated snapshot, in which every existing
// instance and volume sits on the standalone member. A management handoff
// that switches to cluster mode runs it before it stops the roles, so a
// journal the successor could not migrate, or a revision it could not
// activate after migrating, leaves the running deployment untouched. A
// journal that is already in cluster mode has nothing to migrate.
func (j *Journal) CheckClusterMigration(ctx context.Context, migration ClusterMigration, next manifest.Set) (ClusterMigrationReport, error) {
	report := ClusterMigrationReport{Member: migration.Original}
	if j.enrollment != nil {
		report.AlreadyCluster = true
		return report, nil
	}
	if _, err := manifest.NewEnrollmentIndex(migration.Members); err != nil {
		return report, errors.Join(ErrUnsafe, err)
	}
	enrollment := make(map[string]uuid.UUID, len(migration.Members))
	for _, member := range migration.Members {
		enrollment[member.Name] = member.ID
	}
	h, entries, err := j.export(ctx)
	if err != nil {
		return report, err
	}
	if report, err = planClusterMigration(h, entries, migration, enrollment); err != nil {
		return report, err
	}
	members := slices.Sorted(maps.Keys(enrollment))
	if next.PruneEnabled() {
		return report, fmt.Errorf("%w: cluster handoff requires pruning to be paused", ErrUnsafe)
	}
	if _, err := manifest.EncodeClusterSnapshot(next, members); err != nil {
		return report, errors.Join(ErrUnsafe, err)
	}
	migrated, err := manifest.DecodeClusterSnapshot(h.Snapshot, members)
	if err != nil {
		return report, errors.Join(ErrClusterMigration, err)
	}
	if err := manifest.CheckPlacementTransition(migrated, next); err != nil {
		return report, fmt.Errorf("%w: existing resources stay on the standalone member %s in the switch; move them in a later revision: %w",
			ErrPlacementTransition, migration.Original, err)
	}
	return report, nil
}

// planClusterMigration rewrites the exported header and entries in place. It
// collects every problem so a dry run can list them together.
func planClusterMigration(h *header, entries []Entry, migration ClusterMigration, enrollment map[string]uuid.UUID) (ClusterMigrationReport, error) {
	report := ClusterMigrationReport{Member: migration.Original, Generation: h.Active.Generation}
	var problems []string
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	result := func() (ClusterMigrationReport, error) {
		report.Problems = problems
		if len(problems) == 0 {
			return report, nil
		}
		return report, fmt.Errorf("%w: %s", ErrClusterMigration, strings.Join(problems, "; "))
	}
	original, ok := enrollment[migration.Original]
	if !ok {
		fail("the standalone member %q is not enrolled", migration.Original)
		return result()
	}
	if len(migration.Pools) == 0 {
		fail("the standalone member %q has no approved pools", migration.Original)
		return result()
	}
	if len(h.Enrollment) != 0 || len(h.MemberPolicies) != 0 || h.OriginalMember != uuid.Nil {
		fail("the header already carries member records")
	}

	// Cluster mode does not prune. A removal authorization whose incarnation
	// is gone authorizes nothing and is dropped; an outstanding one would be
	// silently cancelled and fails the migration instead.
	for _, target := range h.PruneTargets {
		outstanding := false
		for _, entry := range entries {
			if entry.Key == target.Key && (entry.Pending != nil && entry.Pending.Marker.Resource == target.Resource ||
				entry.Applied != nil && entry.Applied.Marker.Resource == target.Resource) {
				outstanding = true
			}
		}
		if outstanding {
			fail("%s/%s has an outstanding prune authorization", target.Key.Project, target.Key.Name)
		} else {
			report.DroppedPruneTargets++
		}
	}
	h.PruneEnabled, h.PruneTargets = false, nil

	switch {
	case len(h.Snapshot) != 0:
		if err := migrateSnapshot(h, &report, migration, enrollment, fail); err != nil {
			fail("the stored snapshot cannot be placed: %v", err)
		}
	case h.Active.Generation != 0:
		// Cluster activation checks placement against the stored predecessor.
		fail("the active revision has no stored snapshot; the standalone runtime stores it when it next accepts the revision")
	}

	// The original broker keeps its epoch, generation high-water, binding IDs
	// and refresh claims as the original member's policy.
	if h.Policy != nil {
		h.MemberPolicies = map[uuid.UUID]PolicyPublication{original: *h.Policy}
		h.Policy = nil
		report.PolicyMoved = true
	}
	h.OriginalMember = original
	h.Enrollment = enrollment
	report.RefreshClaims, report.Bound, report.Images, report.DiskImports = len(h.RefreshClaims), len(h.Bound), len(h.Images), len(h.DiskImports)

	for i := range entries {
		entry := &entries[i]
		if err := migrateEntry(entry, original, migration.Pools); err != nil {
			fail("%v", err)
			continue
		}
		switch entry.Key.Kind {
		case manifest.InstanceKind:
			report.Instances++
		case manifest.StorageVolumeKind:
			report.Volumes++
		}
		if entry.Pending != nil {
			report.PendingIntents++
		}
		if entry.Applied != nil {
			report.AppliedRecords++
		}
		if entry.Launch != nil {
			report.Launches++
		}
		report.RetiredIntents += len(entry.RetiredIntents)
	}
	return result()
}

func migrateSnapshot(h *header, report *ClusterMigrationReport, migration ClusterMigration, enrollment map[string]uuid.UUID, fail func(string, ...any)) error {
	set, err := manifest.DecodeSnapshot(h.Snapshot)
	if err != nil {
		return err
	}
	for i := range set.Instances {
		instance := &set.Instances[i]
		if instance.Spec.Placement != nil {
			fail("instance %s/%s already declares placement", instance.Metadata.Project, instance.Metadata.Name)
		}
		instance.Spec.Placement = &manifest.Placement{Member: migration.Original}
	}
	for i := range set.StorageVolumes {
		volume := &set.StorageVolumes[i]
		if volume.Spec.Placement != nil {
			fail("volume %s/%s already declares placement", volume.Metadata.Project, volume.Metadata.Name)
		}
		if !slices.Contains(migration.Pools, volume.Spec.Pool) {
			fail("volume %s/%s is declared in pool %s, which is not approved on the standalone member",
				volume.Metadata.Project, volume.Metadata.Name, volume.Spec.Pool)
		}
		volume.Spec.Placement = &manifest.Placement{Member: migration.Original}
	}
	if set.PruneEnabled() {
		disabled := false
		set.IncusOps.Spec.Prune = &disabled
		report.PruneDisabled = true
	}
	report.SnapshotInstances, report.SnapshotVolumes = len(set.Instances), len(set.StorageVolumes)
	data, err := manifest.EncodeClusterSnapshot(set, slices.Sorted(maps.Keys(enrollment)))
	if err != nil {
		return err
	}
	h.Snapshot = data
	return nil
}

// migrateEntry assigns a standalone record to the original enrollment.
// Instance keys stay project-wide and their operations carry the member;
// local volume keys carry the member themselves.
func migrateEntry(entry *Entry, original uuid.UUID, pools []string) error {
	unassigned := entry.Key.Member == "" && (entry.Pending == nil || entry.Pending.Member == "") &&
		(entry.Applied == nil || entry.Applied.Member == "")
	for _, retired := range entry.RetiredIntents {
		unassigned = unassigned && retired.Member == ""
	}
	if !unassigned {
		return fmt.Errorf("%s %s/%s already names a member", entry.Key.Kind, entry.Key.Project, entry.Key.Name)
	}
	member := original.String()
	switch entry.Key.Kind {
	case manifest.InstanceKind:
		if entry.Pending != nil {
			entry.Pending.Member = member
		}
		if entry.Applied != nil {
			entry.Applied.Member = member
		}
		for i := range entry.RetiredIntents {
			entry.RetiredIntents[i].Member = member
		}
	case manifest.StorageVolumeKind:
		if !slices.Contains(pools, entry.Key.Pool) {
			return fmt.Errorf("volume record %s/%s is in pool %s, which is not approved on the standalone member",
				entry.Key.Project, entry.Key.Name, entry.Key.Pool)
		}
		entry.Key.Member = member
	default:
		return fmt.Errorf("unknown record kind %s", entry.Key.Kind)
	}
	return nil
}

// export reads a consistent copy of the header and all entries.
func (j *Journal) export(ctx context.Context) (*header, []Entry, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.ready(ctx); err != nil {
		return nil, nil, err
	}
	h, err := j.readHeader(ctx)
	if err != nil {
		return nil, nil, err
	}
	entries, err := j.readEntries(ctx)
	if err != nil {
		return nil, nil, err
	}
	copied := document{Header: h}.DeepCopy().Header
	out := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, *document{Entry: &entry}.DeepCopy().Entry)
	}
	return copied, out, nil
}

func writeClusterJournal(ctx context.Context, path string, binding Binding, enrollment map[string]uuid.UUID, h *header, entries []Entry) error {
	j, err := openJournal(ctx, path, binding, true, enrollment)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		id, err := j.entryKeyID(entry.Key)
		if err != nil {
			_ = j.Close()
			return errors.Join(ErrClusterMigration, err)
		}
		if err := j.state.Create(ctx, newDocument(id, document{Entry: &entry})); err != nil {
			_ = j.Close()
			return fmt.Errorf("write a migrated record: %w", errors.Join(ErrUnavailable, err))
		}
	}
	j.mu.Lock()
	err = j.modify(ctx, newDocument(headerID, document{}), func(doc *document) error {
		doc.Header = h
		return nil
	})
	j.mu.Unlock()
	if err == nil {
		err = j.validate(ctx)
	}
	if err != nil {
		err = errors.Join(ErrClusterMigration, err)
	}
	return errors.Join(err, j.Close())
}

// verifyClusterJournal reopens the written journal in cluster mode and
// compares its header and every record with the planned content.
func verifyClusterJournal(ctx context.Context, path string, binding Binding, members []manifest.MemberEnrollment, h *header, entries []Entry) error {
	check, err := OpenCluster(ctx, path, binding, members)
	if err != nil {
		return errors.Join(ErrClusterMigration, err)
	}
	defer func() { _ = check.Close() }()
	written, records, err := check.export(ctx)
	if err != nil {
		return errors.Join(ErrClusterMigration, err)
	}
	same, err := sameContent(document{Header: h}, document{Header: written})
	if err != nil || !same || len(records) != len(entries) {
		return fmt.Errorf("%w: the written journal header or record count differs from the plan", ErrClusterMigration)
	}
	planned := make(map[string]Entry, len(entries))
	for _, entry := range entries {
		id, err := keyID(entry.Key)
		if err != nil {
			return errors.Join(ErrClusterMigration, err)
		}
		planned[id] = entry
	}
	for _, record := range records {
		id, err := keyID(record.Key)
		if err != nil {
			return errors.Join(ErrClusterMigration, err)
		}
		want, ok := planned[id]
		if !ok {
			return fmt.Errorf("%w: the written journal has an unplanned record", ErrClusterMigration)
		}
		if same, err := sameContent(document{Entry: &want}, document{Entry: &record}); err != nil || !same {
			return fmt.Errorf("%w: a written record differs from the plan", ErrClusterMigration)
		}
	}
	return nil
}

func sameContent(a, b document) (bool, error) {
	left, err := json.Marshal(a)
	if err != nil {
		return false, err
	}
	right, err := json.Marshal(b)
	if err != nil {
		return false, err
	}
	return bytes.Equal(left, right), nil
}

// checkEnrollmentChange names the difference when the journal is already in
// cluster mode for another enrollment.
func checkEnrollmentChange(ctx context.Context, path string, want map[string]uuid.UUID) error {
	h, err := readRawHeader(ctx, path)
	if err != nil || len(h.Enrollment) == 0 || maps.Equal(h.Enrollment, want) {
		// Not a changed enrollment: the standalone open reports the real cause.
		return nil
	}
	var added, removed, reenrolled []string
	for name, id := range want {
		switch recorded, ok := h.Enrollment[name]; {
		case !ok:
			added = append(added, name)
		case recorded != id:
			reenrolled = append(reenrolled, name)
		}
	}
	for name := range h.Enrollment {
		if _, ok := want[name]; !ok {
			removed = append(removed, name)
		}
	}
	slices.Sort(added)
	slices.Sort(removed)
	slices.Sort(reenrolled)
	return fmt.Errorf("%w (added: %v, removed: %v, new enrollment ID: %v)", ErrEnrollmentChanged, added, removed, reenrolled)
}

// readRawHeader reads the header without checking the binding.
func readRawHeader(ctx context.Context, path string) (*header, error) {
	if err := registerStore(); err != nil {
		return nil, ErrUnavailable
	}
	st, backing, err := openState(path, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = backing.Close() }()
	j := &Journal{state: st, store: backing}
	h, err := j.readHeader(ctx)
	if err != nil {
		return nil, err
	}
	return document{Header: h}.DeepCopy().Header, nil
}

// keepStandalone links the original journal next to it. An existing backup
// of another file is never overwritten.
func keepStandalone(path string) error {
	backup := path + clusterMigrationBackup
	err := os.Link(path, backup)
	if errors.Is(err, os.ErrExist) {
		current, errCurrent := os.Stat(path)
		kept, errKept := os.Stat(backup)
		if errCurrent != nil || errKept != nil || !os.SameFile(current, kept) {
			return fmt.Errorf("%w: %s already exists and is not this journal", ErrClusterMigration, backup)
		}
		err = nil
	}
	if err != nil {
		return ioError("keep the standalone journal as "+backup, err)
	}
	return syncDir(filepath.Dir(path))
}

func copyFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return ioError("open the journal to copy", err)
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return ioError("create the journal copy", err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return ioError("copy the journal", err)
	}
	if err := dst.Close(); err != nil {
		return ioError("close the journal copy", err)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return ioError("open the journal directory", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return ioError("sync the journal directory", err)
	}
	return nil
}

func ioError(action string, err error) error {
	return fmt.Errorf("%s: %w", action, errors.Join(ErrUnavailable, err))
}

package journal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// ErrClusterMigration reports a standalone record that cannot be assigned to
// exactly one enrollment. The journal on disk is left unchanged.
var ErrClusterMigration = errors.New("standalone journal cannot be migrated to cluster mode")

// ClusterMigration names the enrollment that receives every record of a
// standalone journal. The caller takes Original from explicit configuration;
// the migration never infers it from native state.
type ClusterMigration struct {
	Members  []manifest.MemberEnrollment
	Original string
	// Pools are the approved local pools of the original member. Every
	// standalone volume record must lie in one of them.
	Pools []string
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
	if err := MigrateToCluster(ctx, path, binding, migration); err != nil {
		return nil, false, err
	}
	j, err = OpenCluster(ctx, path, binding, migration.Members)
	return j, err == nil, err
}

// MigrateToCluster converts a standalone journal in place. It keeps the
// revision fences, native ownership, applied and retirement records and
// incarnations, and assigns them to the original member's enrollment. A
// journal that is already in cluster mode for the same enrollment is left
// unchanged. Any record that does not map to exactly one enrollment fails the
// migration before anything is written.
func MigrateToCluster(ctx context.Context, path string, binding Binding, migration ClusterMigration) error {
	if _, err := manifest.NewEnrollmentIndex(migration.Members); err != nil {
		return errors.Join(ErrUnsafe, err)
	}
	enrollment := make(map[string]uuid.UUID, len(migration.Members))
	for _, member := range migration.Members {
		enrollment[member.Name] = member.ID
	}
	original, ok := enrollment[migration.Original]
	if !ok || len(migration.Pools) == 0 {
		return fmt.Errorf("%w: the original member must be enrolled with its approved pools", ErrClusterMigration)
	}
	if existing, err := OpenCluster(ctx, path, binding, migration.Members); err == nil {
		return existing.Close()
	} else if !errors.Is(err, ErrWrongJournal) {
		return err
	}
	// The source handle holds the database lock until the replacement is in
	// place, so no other process can write the standalone journal meanwhile.
	source, err := Open(ctx, path, binding)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	h, entries, err := source.export(ctx)
	if err != nil {
		return err
	}
	if err := migrateHeader(h, entries, enrollment, migration.Original, migration.Pools); err != nil {
		return err
	}
	for i := range entries {
		if err := migrateEntry(&entries[i], original, migration.Pools); err != nil {
			return err
		}
	}
	temp := path + clusterMigrationTemp
	// A leftover from an interrupted run was never the journal of record.
	if err := os.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ErrUnavailable
	}
	if err := writeClusterJournal(ctx, temp, binding, enrollment, h, entries); err != nil {
		_ = os.Remove(temp)
		return err
	}
	check, err := OpenCluster(ctx, temp, binding, migration.Members)
	if err != nil {
		_ = os.Remove(temp)
		return errors.Join(ErrClusterMigration, err)
	}
	written, err := check.List(ctx)
	_ = check.Close()
	if err != nil || len(written) != len(entries) {
		_ = os.Remove(temp)
		return errors.Join(ErrClusterMigration, err)
	}
	if err := keepStandalone(path); err != nil {
		_ = os.Remove(temp)
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return ErrUnavailable
	}
	return syncDir(filepath.Dir(path))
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

func migrateHeader(h *header, entries []Entry, enrollment map[string]uuid.UUID, original string, pools []string) error {
	if len(h.Enrollment) != 0 || len(h.MemberPolicies) != 0 {
		return fmt.Errorf("%w: the header already carries member records", ErrClusterMigration)
	}
	// Cluster mode does not prune. A removal authorization whose incarnation
	// is gone authorizes nothing and is dropped; an outstanding one would be
	// silently cancelled and fails the migration instead.
	for _, target := range h.PruneTargets {
		for _, entry := range entries {
			if entry.Key == target.Key && (entry.Pending != nil && entry.Pending.Marker.Resource == target.Resource ||
				entry.Applied != nil && entry.Applied.Marker.Resource == target.Resource) {
				return fmt.Errorf("%w: %s/%s has an outstanding prune authorization", ErrClusterMigration, target.Key.Project, target.Key.Name)
			}
		}
	}
	h.PruneEnabled, h.PruneTargets = false, nil
	h.Enrollment = enrollment
	if len(h.Snapshot) == 0 {
		return nil
	}
	set, err := manifest.DecodeSnapshot(h.Snapshot)
	if err != nil {
		return errors.Join(ErrClusterMigration, err)
	}
	for i := range set.Instances {
		if set.Instances[i].Spec.Placement != nil {
			return fmt.Errorf("%w: a standalone snapshot declares placement", ErrClusterMigration)
		}
		set.Instances[i].Spec.Placement = &manifest.Placement{Member: original}
	}
	for i := range set.StorageVolumes {
		volume := set.StorageVolumes[i]
		if volume.Spec.Placement != nil {
			return fmt.Errorf("%w: a standalone snapshot declares placement", ErrClusterMigration)
		}
		if !slices.Contains(pools, volume.Spec.Pool) {
			return fmt.Errorf("%w: volume %s/%s is declared in pool %s, which is not approved on the original member",
				ErrClusterMigration, volume.Metadata.Project, volume.Metadata.Name, volume.Spec.Pool)
		}
		set.StorageVolumes[i].Spec.Placement = &manifest.Placement{Member: original}
	}
	members := make([]string, 0, len(enrollment))
	for name := range enrollment {
		members = append(members, name)
	}
	slices.Sort(members)
	data, err := manifest.EncodeClusterSnapshot(set, members)
	if err != nil {
		return errors.Join(ErrClusterMigration, err)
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
		return fmt.Errorf("%w: %s %s/%s already names a member", ErrClusterMigration, entry.Key.Kind, entry.Key.Project, entry.Key.Name)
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
			return fmt.Errorf("%w: volume %s/%s is in pool %s, which is not approved on the original member",
				ErrClusterMigration, entry.Key.Project, entry.Key.Name, entry.Key.Pool)
		}
		entry.Key.Member = member
	default:
		return fmt.Errorf("%w: unknown record kind %s", ErrClusterMigration, entry.Key.Kind)
	}
	return nil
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
			return ErrUnavailable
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
	return errors.Join(err, j.Close())
}

// keepStandalone links the original journal next to it. An existing backup
// of another file is never overwritten.
func keepStandalone(path string) error {
	backup := path + clusterMigrationBackup
	err := os.Link(path, backup)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrExist) {
		return ErrUnavailable
	}
	current, errCurrent := os.Stat(path)
	kept, errKept := os.Stat(backup)
	if errCurrent != nil || errKept != nil || !os.SameFile(current, kept) {
		return fmt.Errorf("%w: %s already exists", ErrClusterMigration, backup)
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return ErrUnavailable
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return ErrUnavailable
	}
	return nil
}

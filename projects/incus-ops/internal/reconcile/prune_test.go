package reconcile

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// disposableInstance is the desired instance with a root that Delete may remove.
func disposableInstance(policy string) manifest.Instance {
	instance := desiredInstance()
	instance.Spec.RootLifecycle = "Disposable"
	instance.Spec.DeletionPolicy = policy
	return instance
}

// prunableDaemon reports the workload as an owned OCI container with a native
// identity and a root disk, and counts instance DELETE requests. The identity
// is kept across writes, as Incus keeps volatile keys.
func prunableDaemon(daemon *fixture, incarnation string) *int {
	deletes := new(int)
	daemon.change(func(f *fixture) {
		previous := f.intercept
		f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/1.0/instances/" + name + "/snapshots", "/1.0/instances/" + name + "/backups":
				reply(w, http.StatusOK, []string{})
				return true
			case "/1.0/instances/" + name:
				if r.Method == http.MethodDelete {
					*deletes++
					f.workload = nil
					f.etag++
					f.accept(w)
					return true
				}
				if r.Method == http.MethodGet && f.workload != nil {
					if f.workload.Config == nil {
						f.workload.Config = api.ConfigMap{}
					}
					if f.workload.Config["volatile.uuid"] == "" {
						f.workload.Config["volatile.uuid"] = incarnation
					}
					f.workload.Config["image.type"] = "oci"
					f.workload.ExpandedConfig = f.workload.Config
					f.workload.ExpandedDevices = api.DevicesMap{"root": {"type": "disk", "path": "/", "pool": pool}}
				}
			}
			return previous != nil && previous(w, r)
		}
	})
	return deletes
}

func deleteCount(daemon *fixture, deletes *int) int {
	var count int
	daemon.change(func(*fixture) { count = *deletes })
	return count
}

// The key on the incarnation is the only deletion evidence. An unapplied Git
// change in either direction does not alter what the removal may delete.
func TestDeletionPolicyDecidesPruneFromAppliedKey(t *testing.T) {
	for _, policy := range []string{"Retain", "Delete"} {
		t.Run(policy, func(t *testing.T) {
			ctx := t.Context()
			a, daemon, _, rev, _ := testApplier(t)
			deletes := prunableDaemon(daemon, uuid.NewString())
			if err := a.Instance(ctx, disposableInstance(policy), rev); err != nil {
				t.Fatal(err)
			}
			// Git would now declare the opposite policy, but that revision is
			// never applied. The removal follows the key the instance carries.
			deletable, err := a.Deletable(ctx, instanceKey, rev)
			if err != nil || deletable != (policy == "Delete") {
				t.Fatalf("applied %s observed deletable=%t: %v", policy, deletable, err)
			}
			err = a.Prune(ctx, instanceKey, rev, nil, func() error { return nil })
			if policy == "Retain" {
				if !errors.Is(err, ErrUnsupported) || deleteCount(daemon, deletes) != 0 {
					t.Fatalf("retained instance was pruned: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if deleteCount(daemon, deletes) != 1 {
				t.Fatal("applied Delete did not remove the instance exactly once")
			}
		})
	}
}

// A policy-only change in Git is applied by an update that rewrites the key.
// Until then the old key stays effective.
func TestPolicyChangeRewritesKeyBeforeRemoval(t *testing.T) {
	ctx := t.Context()
	a, daemon, _, rev, _ := testApplier(t)
	deletes := prunableDaemon(daemon, uuid.NewString())
	if err := a.Instance(ctx, disposableInstance("Retain"), rev); err != nil {
		t.Fatal(err)
	}
	if err := a.Instance(ctx, disposableInstance("Delete"), rev); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(f *fixture) {
		if f.workload.Config[deletionPolicyKey] != "Delete" {
			t.Fatalf("policy-only update left the key %q", f.workload.Config[deletionPolicyKey])
		}
	})
	if deletable, err := a.Deletable(ctx, instanceKey, rev); err != nil || !deletable {
		t.Fatalf("rewritten Delete key not observed: %t, %v", deletable, err)
	}
	if err := a.Prune(ctx, instanceKey, rev, nil, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if deleteCount(daemon, deletes) != 1 {
		t.Fatal("rewritten Delete did not remove the instance exactly once")
	}
}

// Legacy objects have no key, and an unreadable value is not Delete. Neither
// grants deletion.
func TestMissingOrUnknownPolicyNeverPrunes(t *testing.T) {
	for _, value := range []string{"", "Maybe"} {
		t.Run("value="+value, func(t *testing.T) {
			ctx := t.Context()
			a, daemon, _, rev, _ := testApplier(t)
			deletes := prunableDaemon(daemon, uuid.NewString())
			if err := a.Instance(ctx, disposableInstance("Delete"), rev); err != nil {
				t.Fatal(err)
			}
			daemon.change(func(f *fixture) {
				if value == "" {
					delete(f.workload.Config, deletionPolicyKey)
				} else {
					f.workload.Config[deletionPolicyKey] = value
				}
			})
			if deletable, err := a.Deletable(ctx, instanceKey, rev); err != nil || deletable {
				t.Fatalf("%q granted deletion: %t, %v", value, deletable, err)
			}
			if err := a.Prune(ctx, instanceKey, rev, nil, func() error { return nil }); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("%q pruned: %v", value, err)
			}
			if deleteCount(daemon, deletes) != 0 {
				t.Fatalf("%q sent a delete", value)
			}
		})
	}
}

// A copy carries the marker and the key but a different native identity. It
// is never a prune target and no name-only delete reaches it.
func TestReplacementIncarnationIsNeverPruned(t *testing.T) {
	ctx := t.Context()
	a, daemon, _, rev, _ := testApplier(t)
	deletes := prunableDaemon(daemon, uuid.NewString())
	if err := a.Instance(ctx, disposableInstance("Delete"), rev); err != nil {
		t.Fatal(err)
	}
	daemon.change(func(f *fixture) {
		f.workload.Config["volatile.uuid"] = uuid.NewString()
	})
	if _, err := a.Deletable(ctx, instanceKey, rev); !errors.Is(err, journal.ErrOwnership) {
		t.Fatalf("copied incarnation was observed: %v", err)
	}
	if err := a.Prune(ctx, instanceKey, rev, nil, func() error { return nil }); !errors.Is(err, journal.ErrOwnership) {
		t.Fatalf("copied incarnation was pruned: %v", err)
	}
	if deleteCount(daemon, deletes) != 0 {
		t.Fatal("name-only delete reached the replacement")
	}
}

// TEMPORARY DIAGNOSTIC: remove before the fix commit.
func TestDiagnosePruneConditions(t *testing.T) {
	ctx := t.Context()
	a, daemon, _, rev, _ := testApplier(t)
	prunableDaemon(daemon, uuid.NewString())
	if err := a.Instance(ctx, disposableInstance("Delete"), rev); err != nil {
		t.Fatal(err)
	}
	entry, live, err := a.entryAndRead(ctx, instanceKey, rev)
	var report string
	report += fmt.Sprintf("entryErr=%v\n", err)
	if live.instance != nil {
		i := live.instance
		report += fmt.Sprintf("status=%v type=%v ephemeral=%v stateful=%v img=%q oci=%q\n", i.StatusCode, i.Type, i.Ephemeral, i.Stateful, i.Config["image.type"], i.ExpandedConfig["volatile.container.oci"])
		report += fmt.Sprintf("cfgBootAuto=%q expBootAuto=%q expBootRestart=%q cfgBootRestart=%q protect=%q\n", i.Config["boot.autostart"], i.ExpandedConfig["boot.autostart"], i.ExpandedConfig["boot.autorestart"], i.Config["boot.autorestart"], i.ExpandedConfig["security.protection.delete"])
		report += fmt.Sprintf("expDevices=%v\n", i.ExpandedDevices)
	}
	report += fmt.Sprintf("applied=%+v\n", entry.Applied)
	if entry.Applied != nil {
		report += fmt.Sprintf("uuidMatch=%t resourceMatch=%t lifecycleDisposable=%t\n", live.nativeUUID() == entry.Applied.NativeUUID, live.marker.Resource == entry.Applied.Marker.Resource, entry.Applied.Lifecycle == journal.Disposable)
	}
	inv := a.native.CheckPruneInventory(ctx, name)
	report += fmt.Sprintf("inventoryErr=%v\n", inv)
	perr := a.Prune(ctx, instanceKey, rev, nil, func() error { return nil })
	report += fmt.Sprintf("pruneErr=%v\n", perr)
	t.Fatal(report)
}

package reconcile

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/journal"
)

// TestRetainedInstanceSurvivesManualRename covers a Retain instance whose
// declaration is removed and then renamed in Incus. Retain never deletes it or
// forgets its identity, and declaring the same identity again renames it back
// and manages it.
func TestRetainedInstanceSurvivesManualRename(t *testing.T) {
	a, daemon, store, rev, _ := testApplier(t)
	ctx := t.Context()
	instance := desiredInstance()
	instance.Spec.PowerState = "Stopped"
	const renamed = "renamed-workload"
	incarnation := uuid.NewString()
	var deletes, renamedWrites int
	daemon.change(func(f *fixture) {
		f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/1.0/instances/"):
				deletes++
				replyError(w, http.StatusBadRequest)
				return true
			case r.URL.Path == "/1.0/projects/"+project:
				reply(w, http.StatusOK, api.Project{Name: project, ProjectPut: api.ProjectPut{Config: api.ConfigMap{"restricted": "true"}}})
				return true
			case r.Method == http.MethodGet && r.URL.Path == "/1.0/instances/"+name && f.workload != nil && f.workload.Name == name:
				f.workload.Config["volatile.uuid"] = incarnation
				return false
			case r.URL.Path == "/1.0/instances/"+name && f.workload != nil && f.workload.Name == renamed:
				replyError(w, http.StatusNotFound)
				return true
			case r.URL.Path == "/1.0/instances/"+renamed && f.workload != nil && f.workload.Name == renamed:
				switch r.Method {
				case http.MethodGet:
					w.Header().Set("ETag", f.instanceTag())
					reply(w, http.StatusOK, f.workload)
				case http.MethodPost:
					post := decode[api.InstancePost](t, r)
					if post.Name != name {
						t.Error("rename target is not the declared name")
					}
					f.workload.Name = post.Name
					renamedWrites++
					f.accept(w)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					replyError(w, http.StatusBadRequest)
				}
				return true
			case r.Method == http.MethodGet && r.URL.Path == "/1.0/instances" && f.workload != nil && f.workload.Name == renamed:
				reply(w, http.StatusOK, []api.Instance{*f.workload})
				return true
			}
			return false
		}
	})

	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatal(err)
	}
	before, err := store.Get(ctx, instanceKey)
	if err != nil || before.Applied == nil || before.Applied.NativeUUID != incarnation {
		t.Fatalf("journal did not record the incarnation: %+v, %v", before.Applied, err)
	}

	// The declaration is removed. Retain records the retention of the live object.
	if err := a.Retain(ctx, instanceKey, rev); err != nil {
		t.Fatalf("retain before the rename: %v", err)
	}
	daemon.change(func(f *fixture) { f.workload.Name = renamed })

	// Under its old name the object is no longer found, so Retain refuses to
	// record anything for it. The journal keeps its identity.
	if err := a.Retain(ctx, instanceKey, rev); !errors.Is(err, journal.ErrOwnership) {
		t.Fatalf("retain of a renamed instance returned %v, want ErrOwnership", err)
	}
	kept, err := store.Get(ctx, instanceKey)
	if err != nil || kept.Applied == nil || kept.Applied.Marker != before.Applied.Marker || kept.Applied.NativeUUID != incarnation {
		t.Fatalf("manual rename changed the recorded identity: %+v, %v", kept.Applied, err)
	}
	if deletes != 0 {
		t.Fatalf("retention deleted the renamed instance %d times", deletes)
	}

	// Declaring the same identity again restores its name and manages it.
	if err := a.Instance(ctx, instance, rev); err != nil {
		t.Fatalf("redeclared instance: %v", err)
	}
	daemon.change(func(f *fixture) {
		if f.workload.Name != name || f.workload.Config["volatile.uuid"] != incarnation || renamedWrites != 1 {
			t.Fatalf("redeclaration did not restore the identity: name=%s uuid=%s renames=%d",
				f.workload.Name, f.workload.Config["volatile.uuid"], renamedWrites)
		}
	})
	after, err := store.Get(ctx, instanceKey)
	if err != nil || after.Applied == nil || after.Applied.Marker != before.Applied.Marker {
		t.Fatalf("redeclaration changed durable ownership: %+v, %v", after.Applied, err)
	}
	if deletes != 0 {
		t.Fatalf("redeclaration deleted the instance %d times", deletes)
	}
}

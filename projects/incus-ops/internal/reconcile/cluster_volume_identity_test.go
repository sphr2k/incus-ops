package reconcile

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/incusapi/clusterfake"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

func TestClusterVolumeIdentityUsesEnrolledMemberScope(t *testing.T) {
	ctx := t.Context()
	fake := clusterfake.New(t, project,
		clusterfake.MemberSpec{Name: "node-a", Architecture: "x86_64"},
		clusterfake.MemberSpec{Name: "node-b", Architecture: "x86_64"})
	memberA := manifest.MemberEnrollment{Name: "node-a", ID: fake.Enrollment("node-a")}
	memberB := manifest.MemberEnrollment{Name: "node-b", ID: fake.Enrollment("node-b")}
	client, err := incusapi.ConnectCluster(ctx, incusapi.Config{Project: project,
		Endpoint: fake.Endpoint, ServerCertPEM: fake.CertPEM, ClientCertPEM: fake.CertPEM, ClientKeyPEM: fake.KeyPEM}, []manifest.MemberEnrollment{memberA, memberB})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	store, err := journal.InitializeCluster(ctx, filepath.Join(t.TempDir(), "journal"),
		journal.Binding{Controller: uuid.New(), Server: uuid.New(), Source: uuid.New()}, []manifest.MemberEnrollment{memberA, memberB})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	set, err := manifest.DecodeCluster(project, []string{memberA.Name, memberB.Name}, strings.NewReader(`{
		apiVersion: "incus-ops.io/v1alpha1",
		kind: StorageVolume,
		metadata: {name: persistent-data},
		spec: {pool: test-pool, placement: {member: node-b}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	rev, err := store.ActivateDesiredSnapshot(ctx, journal.Revision{}, strings.Repeat("a", 40), set, nil)
	if err != nil {
		t.Fatal(err)
	}

	key := volumeKey
	key.Member = memberB.ID.String()
	volume := set.StorageVolumes[0]
	guard := func(context.Context, manifest.Identity, journal.Revision) error { return nil }
	a, err := NewForMembers(store, guard, Options{})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := client.ForMember(ctx, memberB.Name)
	if err != nil {
		t.Fatal(err)
	}
	a = a.OnMember(writer, memberB)
	fake.AddVolume(memberA.Name, pool, key.Name, map[string]string{"user.member": "a"}, clusterfake.File{})
	fake.SetOffline(memberB.Name, true)
	if err := a.Volume(ctx, volume, rev); !errors.Is(err, ErrRead) {
		t.Fatalf("offline member returned %v, want read failure", err)
	}
	fake.SetOffline(memberB.Name, false)
	for range 2 {
		if err := a.Volume(ctx, volume, rev); err != nil {
			t.Fatal(err)
		}
	}

	config, ok := fake.Volume(memberB.Name, pool, key.Name)
	if !ok {
		t.Fatal("local create omitted the requested member")
	}
	fake.AddVolume(memberB.Name, pool, "copied-data", config, clusterfake.File{})
	description := "changed"
	volume.Spec.Incus.Description = &description
	if err := a.Volume(ctx, volume, rev); !errors.Is(err, journal.ErrOwnership) {
		t.Fatalf("duplicate marker with missing timestamp returned %v, want ownership conflict", err)
	}

	var creates int
	for _, request := range fake.Requests() {
		if request.Method == http.MethodPost && request.Path == volumePath {
			creates++
			if request.Target != memberB.Name {
				t.Fatalf("volume create escaped its enrolled target: %+v", request)
			}
		}
	}
	if creates != 1 {
		t.Fatalf("expected one volume create, got %d", creates)
	}
}

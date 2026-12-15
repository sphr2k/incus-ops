package incusapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi/clusterfake"
	"github.com/sphr2k/incus-ops/internal/initartifact"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

var (
	launchOwner    = uuid.MustParse("11111111-1111-4111-8111-111111111111")
	launchIdentity = strings.Repeat("c", 64)
	releaseImage   = strings.Repeat("d", 64)
)

// newLaunchCluster is node-a (the endpoint, x86_64) and node-b (aarch64).
func newLaunchCluster(t *testing.T) (*clusterfake.Cluster, *Writer) {
	t.Helper()
	fake := clusterfake.New(t, testProject,
		clusterfake.MemberSpec{Name: "node-a", Architecture: "x86_64"},
		clusterfake.MemberSpec{Name: "node-b", Architecture: "aarch64"})
	var members []manifest.MemberEnrollment
	for _, name := range fake.Names() {
		members = append(members, manifest.MemberEnrollment{Name: name, ID: fake.Enrollment(name)})
	}
	cluster, err := ConnectCluster(t.Context(), Config{Endpoint: fake.Endpoint, Project: fake.Project,
		ServerCertPEM: fake.CertPEM, ClientCertPEM: fake.CertPEM, ClientKeyPEM: fake.KeyPEM}, members)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	writer, err := cluster.ForMember(t.Context(), "node-b")
	if err != nil {
		t.Fatal(err)
	}
	fake.Requests()
	return fake, writer
}

var memberLaunchVolumes = []LaunchVolume{
	{Name: "ops-launch-wrapper", Mode: 0755},
	{Name: "ops-launch-contracts", Mode: 0755},
	{Name: "ops-sockets", UID: 1000, GID: 1000, Mode: 0700},
}

// onlyMemberWrites fails unless every request that is not an inventory list
// reached node-b's own server with target node-b.
func onlyMemberWrites(t *testing.T, requests []clusterfake.Request) {
	t.Helper()
	for _, request := range requests {
		if request.Path == "/1.0/storage-pools/local/volumes/custom" && request.Method == http.MethodGet ||
			request.Path == "/1.0/instances" || strings.HasPrefix(request.Path, "/1.0/cluster/members/") {
			continue
		}
		if request.Server != "node-b" || request.Target != "node-b" {
			t.Fatalf("request %+v did not go to node-b's own address", request)
		}
	}
}

func TestMemberWriterStagesFileProjectionAtItsOwnAddress(t *testing.T) {
	fake, writer := newLaunchCluster(t)
	content := []byte("example static projection")
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	name := fileProjectionName(launchOwner, digest)
	filePath := "/1.0/storage-pools/local/volumes/custom/" + name + "/files"

	projected, err := writer.StageFileProjection(t.Context(), "local", launchOwner, digest, content)
	if err != nil || projected != FileProjectionPath(launchOwner, digest) {
		t.Fatalf("stage member projection = %q, %v", projected, err)
	}
	requests := fake.Requests()
	onlyMemberWrites(t, requests)
	var writes int
	for _, request := range requests {
		if request.Method == http.MethodPost && request.Path == filePath && request.File == fileProjectionContent {
			writes++
		}
	}
	if writes != 1 {
		t.Fatalf("projection file writes = %d, want one", writes)
	}
	if _, found := fake.Volume("node-a", "local", name); found {
		t.Fatal("projection volume was created on the endpoint member")
	}
	if _, err := writer.StageFileProjection(t.Context(), "local", launchOwner, digest, content); err != nil {
		t.Fatalf("restaging same projection: %v", err)
	}
	for _, request := range fake.Requests() {
		if request.Method == http.MethodPost {
			t.Fatalf("restaging sent a duplicate write: %+v", request)
		}
	}
}

func TestEnsureLaunchVolumesCreatesOwnedShiftedVolumesOnlyOnTheMember(t *testing.T) {
	fake, writer := newLaunchCluster(t)
	if err := writer.EnsureLaunchVolumes(t.Context(), "local", launchOwner, launchIdentity, memberLaunchVolumes); err != nil {
		t.Fatal(err)
	}
	requests := fake.Requests()
	onlyMemberWrites(t, requests)
	posts := 0
	for _, request := range requests {
		if request.Method == http.MethodPost && request.Path == "/1.0/storage-pools/local/volumes/custom" {
			posts++
		}
	}
	if posts != 3 {
		t.Fatalf("created %d volumes, want 3", posts)
	}
	for _, spec := range memberLaunchVolumes {
		config, ok := fake.Volume("node-b", "local", spec.Name)
		if !ok || config[BootstrapOwnerKey] != launchOwner.String() || config[BootstrapIdentityKey] != launchIdentity ||
			config["security.shifted"] != "true" {
			t.Fatalf("%s on node-b: %v", spec.Name, config)
		}
		root, _ := fake.VolumeFile("node-b", "local", spec.Name, "/")
		if root.UID != int64(spec.UID) || root.GID != int64(spec.GID) || root.Mode != spec.Mode {
			t.Fatalf("%s root is %d:%d %04o, want %d:%d %04o", spec.Name, root.UID, root.GID, root.Mode, spec.UID, spec.GID, spec.Mode)
		}
		if _, onEndpoint := fake.Volume("node-a", "local", spec.Name); onEndpoint {
			t.Fatalf("%s was created on the endpoint member", spec.Name)
		}
	}
	// A second run verifies without creating or changing anything.
	if err := writer.EnsureLaunchVolumes(t.Context(), "local", launchOwner, strings.Repeat("e", 64), memberLaunchVolumes); err != nil {
		t.Fatalf("verify existing volumes created by an earlier release: %v", err)
	}
	for _, request := range fake.Requests() {
		if request.Method != http.MethodGet || strings.HasSuffix(request.Path, "/sftp") {
			t.Fatalf("verification changed a volume: %+v", request)
		}
	}
}

func TestEnsureLaunchVolumesRefusesAnotherOwnerAndAUsedRootWithTheWrongMode(t *testing.T) {
	t.Run("another owner", func(t *testing.T) {
		fake, writer := newLaunchCluster(t)
		fake.AddVolume("node-b", "local", "ops-launch-contracts", map[string]string{
			BootstrapOwnerKey: uuid.NewString(), BootstrapIdentityKey: launchIdentity, "security.shifted": "true",
		}, clusterfake.File{Mode: 0755})
		err := writer.EnsureLaunchVolumes(t.Context(), "local", launchOwner, launchIdentity, memberLaunchVolumes[1:2])
		if !errors.Is(err, ErrBootstrapResource) {
			t.Fatalf("foreign volume accepted: %v", err)
		}
	})
	t.Run("used root", func(t *testing.T) {
		fake, writer := newLaunchCluster(t)
		fake.AddVolume("node-b", "local", "ops-launch-contracts", map[string]string{
			BootstrapOwnerKey: launchOwner.String(), BootstrapIdentityKey: launchIdentity, "security.shifted": "true",
		}, clusterfake.File{UID: 1000, GID: 1000, Mode: 0700}, "/1.0/instances/app")
		err := writer.EnsureLaunchVolumes(t.Context(), "local", launchOwner, launchIdentity, memberLaunchVolumes[1:2])
		if !errors.Is(err, ErrBootstrapResource) {
			t.Fatalf("root of a mounted volume changed or accepted: %v", err)
		}
		if root, _ := fake.VolumeFile("node-b", "local", "ops-launch-contracts", "/"); root.UID != 1000 || root.Mode != 0700 {
			t.Fatalf("root of a mounted volume was rewritten: %+v", root)
		}
	})
}

func TestEnsureLaunchVolumesRejectsAnInvalidIdentityBeforeAnyRequest(t *testing.T) {
	fake, writer := newLaunchCluster(t)
	if err := writer.EnsureLaunchVolumes(t.Context(), "local", launchOwner, "latest", memberLaunchVolumes); !errors.Is(err, ErrBootstrapResource) {
		t.Fatalf("invalid identity: %v", err)
	}
	if requests := fake.Requests(); len(requests) != 0 {
		t.Fatalf("requests sent: %v", requests)
	}
}

// addRelease places a created, never-started management container of the
// release image on node-b, owned by launchOwner, with the init executable
// and its packaged digest.
func addRelease(fake *clusterfake.Cluster, binary []byte, digest string, edit func(*clusterfake.Instance, *api.Image)) {
	instance := clusterfake.Instance{
		Instance: api.Instance{Name: "ops-broker", Type: "container", Status: "Stopped", StatusCode: api.Stopped,
			InstancePut: api.InstancePut{Architecture: "aarch64", Config: map[string]string{
				"volatile.base_image": releaseImage, "volatile.uuid": uuid.NewString(),
				BootstrapOwnerKey: launchOwner.String(), BootstrapIdentityKey: launchIdentity,
			}}},
		Files: map[string]clusterfake.File{
			initartifact.Path:       {Mode: 0755, Data: binary},
			initartifact.DigestPath: {Mode: 0644, Data: []byte(digest + "\n")},
		},
	}
	image := api.Image{Fingerprint: releaseImage, Architecture: "aarch64", Type: "container", ImagePut: api.ImagePut{Properties: map[string]string{"type": "oci"}}}
	if edit != nil {
		edit(&instance, &image)
	}
	fake.AddInstance("node-b", instance)
	fake.AddImage("node-b", image)
}

func TestReadReleaseInitReturnsTheVerifiedBinaryOfANeverStartedOwnedContainer(t *testing.T) {
	fake, writer := newLaunchCluster(t)
	binary := []byte("synthetic aarch64 init")
	sum := sha256.Sum256(binary)
	addRelease(fake, binary, hex.EncodeToString(sum[:]), nil)
	architecture, got, err := writer.ReadReleaseInit(t.Context(), "ops-broker", launchOwner, releaseImage)
	if err != nil || architecture != "aarch64" || string(got) != string(binary) {
		t.Fatalf("read %q %q: %v", architecture, got, err)
	}
	onlyMemberWrites(t, fake.Requests())
}

func TestReadReleaseInitRejectsAnUnverifiableRelease(t *testing.T) {
	binary := []byte("synthetic aarch64 init")
	sum := sha256.Sum256(binary)
	digest := hex.EncodeToString(sum[:])
	oversized := make([]byte, initartifact.MaxBytes+1)
	oversizedSum := sha256.Sum256(oversized)
	for _, test := range []struct {
		name   string
		digest string
		edit   func(*clusterfake.Instance, *api.Image)
	}{
		{"digest mismatch", strings.Repeat("0", 64), nil},
		{"missing digest file", digest, func(i *clusterfake.Instance, _ *api.Image) { delete(i.Files, initartifact.DigestPath) }},
		{"oversized binary", hex.EncodeToString(oversizedSum[:]), func(i *clusterfake.Instance, _ *api.Image) {
			i.Files[initartifact.Path] = clusterfake.File{Mode: 0755, Data: oversized}
		}},
		{"symlinked init", digest, func(i *clusterfake.Instance, _ *api.Image) {
			i.Files[initartifact.Path] = clusterfake.File{Symlink: true, Mode: 0777, Data: binary}
		}},
		{"not executable", digest, func(i *clusterfake.Instance, _ *api.Image) {
			i.Files[initartifact.Path] = clusterfake.File{Mode: 0644, Data: binary}
		}},
		{"running", digest, func(i *clusterfake.Instance, _ *api.Image) {
			i.Status, i.StatusCode = "Running", api.Running
			i.Config["volatile.last_state.power"] = "RUNNING"
		}},
		{"stopped after an earlier start", digest, func(i *clusterfake.Instance, _ *api.Image) {
			i.Config["volatile.last_state.power"] = "STOPPED"
		}},
		{"foreign owner", digest, func(i *clusterfake.Instance, _ *api.Image) { i.Config[BootstrapOwnerKey] = uuid.NewString() }},
		{"no identity marker", digest, func(i *clusterfake.Instance, _ *api.Image) { delete(i.Config, BootstrapIdentityKey) }},
		{"other base image", digest, func(i *clusterfake.Instance, _ *api.Image) { i.Config["volatile.base_image"] = strings.Repeat("e", 64) }},
		{"image of another architecture", digest, func(_ *clusterfake.Instance, image *api.Image) { image.Architecture = "x86_64" }},
		{"instance of another architecture", digest, func(i *clusterfake.Instance, _ *api.Image) { i.Architecture = "x86_64" }},
		{"not an OCI image", digest, func(_ *clusterfake.Instance, image *api.Image) { image.Properties = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake, writer := newLaunchCluster(t)
			addRelease(fake, binary, test.digest, test.edit)
			if _, got, err := writer.ReadReleaseInit(t.Context(), "ops-broker", launchOwner, releaseImage); !errors.Is(err, initartifact.ErrArtifact) || got != nil {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
	t.Run("instance on another member", func(t *testing.T) {
		fake, writer := newLaunchCluster(t)
		addRelease(fake, binary, digest, nil)
		fake.AddInstance("node-a", clusterfake.Instance{Instance: api.Instance{Name: "ops-reconciler", Type: "container", StatusCode: api.Stopped,
			InstancePut: api.InstancePut{Architecture: "aarch64", Config: map[string]string{"volatile.base_image": releaseImage, "volatile.uuid": uuid.NewString(),
				BootstrapOwnerKey: launchOwner.String(), BootstrapIdentityKey: launchIdentity}}}})
		if _, _, err := writer.ReadReleaseInit(t.Context(), "ops-reconciler", launchOwner, releaseImage); !errors.Is(err, ErrClusterMember) {
			t.Fatalf("foreign member's instance accepted: %v", err)
		}
	})
}

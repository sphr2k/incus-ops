package reconcile

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/incusapi/clusterfake"
	"github.com/sphr2k/incus-ops/internal/initartifact"
	"github.com/sphr2k/incus-ops/internal/initwrap"
	"github.com/sphr2k/incus-ops/internal/journal"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

var (
	memberOwner = uuid.MustParse("22222222-2222-4222-8222-222222222222")
	armInit     = []byte("synthetic aarch64 init")
	amdInit     = []byte("synthetic x86_64 init")
)

func memberLaunchConfig() LaunchConfig {
	return LaunchConfig{Pool: "local", Wrapper: "ops-launch-wrapper", Contracts: "ops-launch-contracts", Sockets: "ops-sockets",
		Init: map[string]*InitPayload{
			"aarch64": {Owner: memberOwner, Binary: armInit},
			"x86_64":  {Owner: memberOwner, Binary: amdInit},
		}}
}

// remoteMember returns node-b's writer in a cluster whose endpoint is
// node-a (x86_64); node-b is aarch64.
func remoteMember(t *testing.T) (*clusterfake.Cluster, *incusapi.Writer) {
	t.Helper()
	fake := clusterfake.New(t, project,
		clusterfake.MemberSpec{Name: "node-a", Architecture: "x86_64"},
		clusterfake.MemberSpec{Name: "node-b", Architecture: "aarch64"})
	var members []manifest.MemberEnrollment
	for _, name := range fake.Names() {
		members = append(members, manifest.MemberEnrollment{Name: name, ID: fake.Enrollment(name)})
	}
	cluster, err := incusapi.ConnectCluster(t.Context(), incusapi.Config{Endpoint: fake.Endpoint, Project: fake.Project,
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

func memberContract(t *testing.T, wrapper journal.Digest) (journal.Launch, []byte) {
	t.Helper()
	binding := "b-" + strings.Repeat("a", 32)
	data, err := initwrap.Contract{Version: policy.Version, BindingID: binding, MinGeneration: 1,
		Socket: socketTarget + "/" + policy.SocketFile, Argv: []string{"/bin/app"}, ExpectedEnv: []string{"TOKEN"}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return journal.Launch{BindingID: binding, Generation: 1, Contract: journal.Hash(data), Wrapper: wrapper}, data
}

func TestRemoteMemberStagesContractAndArchitectureWrapperThroughItsFileAPI(t *testing.T) {
	fake, writer := remoteMember(t)
	volumes, err := OpenMemberLaunchVolumes(memberLaunchConfig(), writer, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = volumes.Close() })
	ctx := t.Context()
	if err := volumes.PrepareMember(ctx, strings.Repeat("c", 64), 1000, 1000); err != nil {
		t.Fatal(err)
	}
	if root, _ := fake.VolumeFile("node-b", "local", "ops-launch-contracts", "/"); root.UID != 0 || root.GID != 0 || root.Mode != 0755 {
		t.Fatalf("contract root is %+v, want root-owned 0755", root)
	}
	if root, _ := fake.VolumeFile("node-b", "local", "ops-sockets", "/"); root.UID != 1000 || root.GID != 1000 || root.Mode != 0700 {
		t.Fatalf("socket root is %+v, want the broker's 0700", root)
	}
	if root, _ := fake.VolumeFile("node-b", "local", "ops-launch-wrapper", "/"); root.UID != 0 || root.GID != 0 || root.Mode != 0755 {
		t.Fatalf("wrapper root is %+v, want root-owned 0755", root)
	}
	// The caller's writer is ignored: the member's own writer is used.
	digest, err := volumes.provisionWrapper(ctx, nil)
	if err != nil || digest != journal.Hash(armInit) {
		t.Fatalf("wrapper %s: %v", digest, err)
	}
	wrapper, ok := fake.VolumeFile("node-b", "local", "ops-launch-wrapper", "/"+wrapperDirectory(digest)+"/"+initFilename)
	if !ok || string(wrapper.Data) != string(armInit) || wrapper.UID != 0 || wrapper.GID != 0 || wrapper.Mode != 0755 {
		t.Fatalf("wrapper on node-b is %+v, want the aarch64 payload, root-owned 0755", wrapper)
	}
	launch, data := memberContract(t, digest)
	if err := volumes.publish(ctx, launch, data); err != nil {
		t.Fatal(err)
	}
	if err := volumes.publish(ctx, launch, data); err != nil {
		t.Fatalf("an identical retry failed: %v", err)
	}
	directory := "/" + contractDirectory(launch)
	dir, _ := fake.VolumeFile("node-b", "local", "ops-launch-contracts", directory)
	file, _ := fake.VolumeFile("node-b", "local", "ops-launch-contracts", directory+"/"+contractFile)
	if !dir.Directory || dir.UID != 0 || dir.GID != 0 || dir.Mode != 0755 ||
		string(file.Data) != string(data) || file.UID != 0 || file.GID != 0 || file.Mode != 0444 {
		t.Fatalf("contract on node-b: directory %+v, file %+v", dir, file)
	}
	if _, err := volumes.read(ctx, nil, launch); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if err := volumes.verifyWrapper(ctx, nil, launch); err != nil {
		t.Fatalf("verify wrapper: %v", err)
	}
	for _, request := range fake.Requests() {
		if request.Path == "/1.0/storage-pools/local/volumes/custom" && request.Method == http.MethodGet ||
			strings.HasPrefix(request.Path, "/1.0/cluster/members/") {
			continue
		}
		if request.Server != "node-b" || request.Target != "node-b" {
			t.Fatalf("request %+v did not go to node-b's own address", request)
		}
	}
	for _, name := range []string{"ops-launch-wrapper", "ops-launch-contracts", "ops-sockets"} {
		if _, onEndpoint := fake.Volume("node-a", "local", name); onEndpoint {
			t.Fatalf("%s was staged on the endpoint member", name)
		}
	}
	fake.SetVolumeFile("node-b", "local", "ops-launch-contracts", directory+"/"+contractFile, clusterfake.File{Mode: 0444, Data: []byte("external change")})
	if err := volumes.publish(ctx, launch, data); !errors.Is(err, ErrLaunch) {
		t.Fatalf("an existing contract was replaced: %v", err)
	}
}

func TestRemoteMemberRefusesTheLegacyWrapper(t *testing.T) {
	_, writer := remoteMember(t)
	volumes, err := OpenMemberLaunchVolumes(memberLaunchConfig(), writer, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	legacy, _ := memberContract(t, "")
	if err := volumes.verifyWrapper(t.Context(), nil, legacy); !errors.Is(err, ErrLaunch) {
		t.Fatalf("legacy wrapper verified on a remote member: %v", err)
	}
	if _, err := launchDevices(volumes, legacy, &api.Instance{}, nil, false, nil); !errors.Is(err, ErrLaunch) {
		t.Fatalf("legacy wrapper mounted on a remote member: %v", err)
	}
	// The reconciler's own member keeps the legacy launch.
	local := &LaunchVolumes{cfg: memberLaunchConfig()}
	if err := local.verifyWrapper(t.Context(), nil, legacy); err != nil {
		t.Fatalf("legacy wrapper refused locally: %v", err)
	}
}

func TestRemoteMemberWithoutAPayloadForItsArchitectureCannotLaunch(t *testing.T) {
	_, writer := remoteMember(t)
	cfg := memberLaunchConfig()
	delete(cfg.Init, "aarch64")
	if _, err := OpenMemberLaunchVolumes(cfg, writer, "node-a"); !errors.Is(err, initartifact.ErrArtifact) {
		t.Fatalf("x86_64 payload accepted for an aarch64 member: %v", err)
	}
}

func TestOpenMemberLaunchVolumesRefusesTheReconcilersOwnMember(t *testing.T) {
	_, writer := remoteMember(t)
	for _, local := range []string{"node-b", ""} {
		if _, err := OpenMemberLaunchVolumes(memberLaunchConfig(), writer, local); !errors.Is(err, ErrLaunch) {
			t.Fatalf("own member %q opened without its local mount: %v", local, err)
		}
	}
}

func TestLocalLaunchVolumesUseTheReconcilerArchitecturePayload(t *testing.T) {
	cfg := memberLaunchConfig()
	cfg.ContractDir = t.TempDir()
	cfg.Init = map[string]*InitPayload{LocalArchitecture(): {Owner: memberOwner, Binary: amdInit}, "riscv64-other": {Owner: memberOwner, Binary: armInit}}
	volumes, err := OpenLaunchVolumes(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = volumes.Close() })
	if volumes.init != cfg.Init[LocalArchitecture()] || volumes.member != nil {
		t.Fatal("local launch volumes did not select the reconciler's own payload")
	}
}

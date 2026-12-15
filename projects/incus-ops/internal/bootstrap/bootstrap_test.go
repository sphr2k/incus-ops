package bootstrap

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"time"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

// withoutLegacyDeclarations is the manifest as the fixed layout admits it:
// IncusOps.spec.credentials and every tokenRef are removed (ADR-044).
func withoutLegacyDeclarations(set manifest.Set) manifest.Set {
	spec := *set.IncusOps
	spec.Spec.Credentials = nil
	set.IncusOps = &spec
	set.Providers = slices.Clone(set.Providers)
	for i := range set.Providers {
		if doppler := set.Providers[i].Spec.Doppler; doppler != nil {
			copied := *doppler
			copied.TokenRef = nil
			set.Providers[i].Spec.Doppler = &copied
		}
	}
	return set
}

func TestBootstrapLayoutUsesTheFixedCredentialVolume(t *testing.T) {
	legacy := monitoringSnapshot(t)
	plan, err := legacy.PlanBootstrap(true)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Options{ClientCert: testInput(t, "synthetic-pem-data"), ClientKey: testInput(t, "synthetic-private-key-data"),
		BrokerTokens: map[string]string{"doppler": testInput(t, "synthetic-token")}}
	cfg.Git.TokenFile = testInput(t, "synthetic-git-read-marker")
	if _, err := makeLayout(legacy, plan, cfg); err == nil || !strings.Contains(err.Error(), "published") {
		t.Fatalf("placeholder must be rejected, got %v", err)
	}

	for _, role := range []manifest.Instance{plan.Reconciler, plan.Broker} {
		role.Spec.Source.OCI.Digest = "sha256:" + strings.Repeat("a", 64)
	}
	// The layout is the same with and without the legacy declarations.
	for _, set := range []manifest.Set{legacy, withoutLegacyDeclarations(legacy)} {
		l, err := makeLayout(set, plan, cfg)
		if err != nil {
			t.Fatal(err)
		}
		// Every credential, the provider token included, belongs to the
		// reconciler's credentials volume. The broker receives none.
		var names []string
		for _, file := range l.credentials {
			names = append(names, file.name)
		}
		if want := []string{"incus-client.crt", "incus-client.key", "git-token", "providers/doppler"}; !slices.Equal(names, want) {
			t.Fatalf("credential files = %v, want %v", names, want)
		}
		d := deployment{layout: l}
		d.commands(cfg, set, strings.Repeat("b", 64))
		reconciler := d.layout.roles[0]
		broker := d.layout.roles[1]
		if mount := reconciler.Devices[manifest.CredentialsVolume]; mount["readonly"] != "true" || mount["path"] != manifest.CredentialsMount {
			t.Fatalf("reconciler must mount the credentials volume read only, got %v", mount)
		}
		for _, volume := range []string{"ops-reconcile-keys", "ops-broker-keys", manifest.CredentialsVolume} {
			if _, found := broker.Devices[volume]; found {
				t.Fatalf("credential volume %s was attached to the broker", volume)
			}
		}
		for _, flag := range []string{"-client-cert /ops-credentials/incus-client.crt", "-client-key /ops-credentials/incus-client.key",
			"-token-file /ops-credentials/git-token"} {
			if !strings.Contains(reconciler.Config["oci.entrypoint"], " "+flag+" ") {
				t.Fatalf("reconciler arguments miss %q: %s", flag, reconciler.Config["oci.entrypoint"])
			}
		}
		if !strings.HasSuffix(reconciler.Config["oci.entrypoint"], " -credentials-dir "+manifest.CredentialsMount) {
			t.Fatalf("reconciler does not name its credential root last: %s", reconciler.Config["oci.entrypoint"])
		}
		if got := broker.Devices["eth0"]["network"]; got != "monitoring-net" {
			t.Fatalf("wrong assigned network: %s", got)
		}
		for _, role := range d.layout.roles {
			command := role.Config["oci.entrypoint"]
			for _, file := range l.credentials {
				if strings.Contains(command, string(file.data)) {
					t.Fatal("bootstrap included a credential value in an entrypoint")
				}
			}
		}
	}
}

func TestBootstrapWiresPinnedControlWithoutUnixVolume(t *testing.T) {
	set := monitoringSnapshot(t)
	plan, err := set.PlanBootstrap(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []manifest.Instance{plan.Reconciler, plan.Broker} {
		role.Spec.Source.OCI.Digest = "sha256:" + strings.Repeat("a", 64)
	}
	cfg := Options{ClientCert: testInput(t, "synthetic-pem-data"), ClientKey: testInput(t, "synthetic-key-data"),
		BrokerTokens: map[string]string{"doppler": testInput(t, "synthetic-token")}}
	cfg.Git.TokenFile = testInput(t, "synthetic-git-token")
	l, err := makeLayout(set, plan, cfg)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	d := deployment{layout: l, state: checkpoint{Owner: id, Broker: plan.Broker.Metadata.Name}}
	d.commands(cfg, set, strings.Repeat("b", 64))
	for i, role := range d.layout.roles {
		for _, name := range []string{"ops-policy", "ops-broker-ack", brokerControlVolume} {
			if _, ok := role.Devices[name]; ok {
				t.Fatalf("legacy IPC volume %s on role %d", name, i)
			}
		}
		if strings.Contains(role.Config["oci.entrypoint"], "-control-dir") {
			t.Fatalf("legacy control flag on role %d", i)
		}
	}
	reconciler, broker := d.layout.roles[0], d.layout.roles[1]
	if device := broker.Devices[incusapi.BrokerExchangeVolume]; device["path"] != incusapi.BrokerExchangeMount ||
		reconciler.Devices[incusapi.BrokerExchangeVolume] != nil {
		t.Fatal("only the broker should mount the pin exchange volume")
	}
	probe, err := liveBrokerControlProbe(reconciler.Config["oci.entrypoint"], id)
	if err != nil || probe == nil || !probe.SelfSigned || probe.broker != broker.Name || probe.Member != id {
		t.Fatalf("bootstrap did not wire a managed broker probe: %v, %v", probe, err)
	}
	if !strings.Contains(broker.Config["oci.entrypoint"], "-control-interface "+incusapi.BrokerControlInterface) ||
		!strings.Contains(broker.Config["oci.entrypoint"], "-control-member "+id.String()) {
		t.Fatal("broker did not receive the matching pinned interface and identity")
	}
}

func TestManagementIdentityTracksRolesAndIgnoresWorkloadChanges(t *testing.T) {
	original, err := monitoringSnapshot(t).ManagementIdentity()
	if err != nil {
		t.Fatal(err)
	}
	// The identity binds authored input, so each change edits the manifests.
	edited := func(file, old, replacement string) string {
		t.Helper()
		set := monitoringSnapshotWith(t, map[string]func(string) string{file: func(doc string) string {
			if !strings.Contains(doc, old) {
				t.Fatalf("%s does not contain %q", file, old)
			}
			return strings.Replace(doc, old, replacement, 1)
		}})
		id, err := set.ManagementIdentity()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if edited("victoriametrics.yaml", "powerState: Running", "powerState: Stopped") != original {
		t.Fatal("workload changes must keep the management authorization")
	}
	if edited("management.yaml", "    gitToken: {provider: reconcile-files, key: git-token}\n", "") == original {
		t.Fatal("management credential changes must require a new authorization")
	}
}

func TestCheckpointKeepsStateAndRejectsDifferentTarget(t *testing.T) {
	root, err := openCheckpoint(filepath.Join(t.TempDir(), "checkpoint"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	first, err := loadStoredCheckpoint(t.Context(), fileCheckpointStore{root}, checkpointExpectation{state: checkpoint{Binding: "first", PlanOnly: false}})
	if err != nil {
		t.Fatal(err)
	}
	first.Authorized = true
	if err := saveStoredCheckpoint(t.Context(), fileCheckpointStore{root}, first); err != nil {
		t.Fatal(err)
	}
	second, err := loadStoredCheckpoint(t.Context(), fileCheckpointStore{root}, checkpointExpectation{state: checkpoint{Binding: "first", PlanOnly: false}})
	if err != nil || first != second {
		t.Fatal("retry changed bootstrap identities or authorization")
	}
	if _, err := loadStoredCheckpoint(t.Context(), fileCheckpointStore{root}, checkpointExpectation{state: checkpoint{Binding: "other", PlanOnly: false}}); err == nil {
		t.Fatal("checkpoint was accepted for a different target")
	}
}

func TestBootstrapPreviewCheckpointCanReplanBeforeWrites(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	first, err := loadStoredCheckpoint(t.Context(), fileCheckpointStore{root}, checkpointExpectation{state: checkpoint{Binding: "first", PlanOnly: true}})
	if err != nil || !first.PlanOnly {
		t.Fatalf("reserve initial plan: %v", err)
	}
	second, err := loadStoredCheckpoint(t.Context(), fileCheckpointStore{root}, checkpointExpectation{state: checkpoint{Binding: "second", PlanOnly: true}})
	if err != nil || !second.PlanOnly || second.Owner == first.Owner {
		t.Fatalf("replan before apply: %v", err)
	}
	if _, err := loadStoredCheckpoint(t.Context(), fileCheckpointStore{root}, checkpointExpectation{state: checkpoint{Binding: "first", PlanOnly: false}}); err == nil {
		t.Fatal("apply accepted the plan replaced by a later review")
	}
	second.PlanOnly = false
	if err := saveStoredCheckpoint(t.Context(), fileCheckpointStore{root}, second); err != nil {
		t.Fatal(err)
	}
	if _, err := loadStoredCheckpoint(t.Context(), fileCheckpointStore{root}, checkpointExpectation{state: checkpoint{Binding: "third", PlanOnly: true}}); err == nil {
		t.Fatal("a new plan replaced a checkpoint already in use for apply")
	}
}

func TestHandoffRequiresExactAuthorization(t *testing.T) {
	const wait = 5 * time.Second
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	revision, identity := strings.Repeat("a", 40), strings.Repeat("b", 64)
	value := []byte(revision + "\n" + identity + "\n")
	finished := make(chan error, 1)
	go func() { finished <- AwaitHandoff(t.Context(), dir, revision, identity, func() error { return nil }) }()
	deadline := time.Now().Add(wait)
	for {
		data, err := policy.ReadFile(root, ReadyFile, 128)
		if err == nil && bytes.Equal(data, value) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reconciler did not publish readiness")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-finished:
		t.Fatalf("reconciler was released before authorization: %v", err)
	default:
	}
	if err := policy.WriteFile(root, HandoffFile, value, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(wait):
		t.Fatal("reconciler stayed paused after correct authorization")
	}
	unexpected := errors.New("already verified preparations must be reused")
	if err := AwaitHandoff(t.Context(), dir, revision, identity, func() error { return unexpected }); err != nil {
		t.Fatal(err)
	}
	if err := AwaitHandoff(t.Context(), dir, strings.Repeat("c", 40), identity, func() error { return unexpected }); err == nil || errors.Is(err, unexpected) {
		t.Fatal("a different revision was permitted to resume")
	}
}

func monitoringSnapshot(t *testing.T) manifest.Set {
	t.Helper()
	return monitoringSnapshotWith(t, nil)
}

// monitoringSnapshotWith decodes the example after editing named files.
func monitoringSnapshotWith(t *testing.T, edits map[string]func(string) string) manifest.Set {
	t.Helper()
	root := "../../examples/monitoring/gitops"
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var docs []io.Reader
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".yaml" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if edit := edits[entry.Name()]; edit != nil {
			data = []byte(edit(string(data)))
		}
		docs = append(docs, bytes.NewReader(data))
	}
	set, err := manifest.Decode("", docs...)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func testInput(t *testing.T, data string) string {
	t.Helper()
	filename := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(filename, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return filename
}

func TestBootstrapGivesOnlyTheReconcilerCertificateStorage(t *testing.T) {
	set := monitoringSnapshot(t)
	plan, err := set.PlanBootstrap(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []manifest.Instance{plan.Reconciler, plan.Broker} {
		role.Spec.Source.OCI.Digest = "sha256:" + strings.Repeat("a", 64)
	}
	cfg := Options{
		ClientCert:   testInput(t, "synthetic-pem-data"),
		ClientKey:    testInput(t, "synthetic-key-data"),
		BrokerTokens: map[string]string{"doppler": testInput(t, "synthetic-token")},
	}
	cfg.Git.TokenFile = testInput(t, "synthetic-git-token")
	l, err := makeLayout(set, plan, cfg)
	if err != nil {
		t.Fatal(err)
	}
	d := deployment{layout: l}
	d.commands(cfg, set, strings.Repeat("b", 64))

	reconciler := d.layout.roles[0]
	broker := d.layout.roles[1]

	certStorage := reconciler.Devices[certStorageVolume]
	if certStorage["path"] != "/ops-certs" || certStorage["readonly"] != "false" {
		t.Fatalf("reconciler must mount ops-certs read-write, got %v", certStorage)
	}
	if !strings.Contains(reconciler.Config["oci.entrypoint"], "-cert-storage-dir /ops-certs") {
		t.Fatalf("reconciler missing certificate storage: %s", reconciler.Config["oci.entrypoint"])
	}
	if strings.Contains(reconciler.Config["oci.entrypoint"], "-acme-ca") || strings.Contains(reconciler.Config["oci.entrypoint"], "-acme-email") {
		t.Fatalf("unexpected ACME override flags when unset: %s", reconciler.Config["oci.entrypoint"])
	}

	if _, leaked := broker.Devices[certStorageVolume]; leaked {
		t.Fatal("broker must never mount reconciler-private ops-certs volume")
	}
	for _, role := range []api.InstancesPost{reconciler, broker} {
		if role.Devices[certExportVolume] != nil || strings.Contains(role.Config["oci.entrypoint"], "-cert-export-dir") {
			t.Fatalf("role %s still carries certificate export settings", role.Name)
		}
	}

	if strings.Contains(reconciler.Config["oci.entrypoint"], "-cluster-member") {
		t.Fatalf("unexpected member scope: %s", reconciler.Config["oci.entrypoint"])
	}
	scoped := cfg
	scoped.ClusterMember = "node-b"
	d3 := deployment{layout: l}
	d3.commands(scoped, set, strings.Repeat("b", 64))
	if entry := d3.layout.roles[0].Config["oci.entrypoint"]; !strings.Contains(entry, "-cluster-member node-b ") ||
		!strings.HasSuffix(entry, "-credentials-dir "+manifest.CredentialsMount) {
		t.Fatalf("reconciler is not scoped to the member: %s", entry)
	}
	if strings.Contains(d3.layout.roles[1].Config["oci.entrypoint"], "-cluster-member") {
		t.Fatal("the broker takes no member scope")
	}

	// Verify optional ACME overrides are forwarded when set.
	cfg.ACMECA = "https://acme-staging-v02.api.letsencrypt.org/directory"
	cfg.ACMEEmail = "ops@example.test"
	d2 := deployment{layout: l}
	d2.commands(cfg, set, strings.Repeat("b", 64))
	entry := d2.layout.roles[0].Config["oci.entrypoint"]
	if !strings.Contains(entry, "-acme-ca "+cfg.ACMECA) || !strings.Contains(entry, "-acme-email "+cfg.ACMEEmail) {
		t.Fatalf("expected optional ACME flags in reconciler entrypoint: %s", entry)
	}

	// A legacy provider that names a control volume cannot place a credential
	// over it: the layout mounts only the credentials volume.
	for _, reserved := range []string{certStorageVolume, certExportVolume} {
		colliding := monitoringSnapshot(t)
		for i := range colliding.Providers {
			if colliding.Providers[i].Spec.LocalFile != nil {
				colliding.Providers[i].Spec.LocalFile.Volume = reserved
				break
			}
		}
		plan2, err := colliding.PlanBootstrap(true)
		if err != nil {
			t.Fatal(err)
		}
		for _, role := range []manifest.Instance{plan2.Reconciler, plan2.Broker} {
			role.Spec.Source.OCI.Digest = "sha256:" + strings.Repeat("a", 64)
		}
		l, err := makeLayout(colliding, plan2, cfg)
		if err != nil {
			t.Fatal(err)
		}
		d := deployment{layout: l}
		d.commands(cfg, colliding, strings.Repeat("b", 64))
		if mount, mounted := d.layout.roles[0].Devices[reserved]; mounted && strings.HasPrefix(mount["path"], manifest.CredentialsMount) {
			t.Fatalf("the reserved volume %s is mounted as a credential", reserved)
		}
	}
}

func TestBootstrapRoleMatchesIgnoresManagedBootDrift(t *testing.T) {
	expected := api.InstancesPost{Name: "incus-ops-reconcile", Type: api.InstanceTypeContainer,
		Source: api.InstanceSource{Type: "image", Fingerprint: "image"},
		InstancePut: api.InstancePut{Architecture: "x86_64", Profiles: []string{}, Devices: api.DevicesMap{},
			Config: api.ConfigMap{"boot.autostart": "true", "boot.autorestart": "true", "oci.entrypoint": "/ko-app/incus-ops reconcile run"}}}
	live := &api.Instance{Name: "incus-ops-reconcile", Type: string(api.InstanceTypeContainer),
		InstancePut: api.InstancePut{Architecture: "x86_64", Profiles: []string{}, Devices: api.DevicesMap{},
			Config: api.ConfigMap{"volatile.base_image": "image", "boot.autostart": "false", "oci.entrypoint": "/ko-app/incus-ops reconcile run"}}}
	// The reconciler repairs derived boot settings on a handed-off role.
	if !bootstrapRoleMatches(live, expected, "") {
		t.Fatal("derived boot drift must not change the handed-off role identity")
	}
	live.Config["oci.entrypoint"] = "/bin/other"
	if bootstrapRoleMatches(live, expected, "") {
		t.Fatal("a changed entrypoint still matched the bootstrap role")
	}
}

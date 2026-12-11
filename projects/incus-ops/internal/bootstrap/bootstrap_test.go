package bootstrap

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"slices"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"
	"time"

	"github.com/sphr2k/incus-ops/internal/manifest"
	"github.com/sphr2k/incus-ops/internal/policy"
)

func TestBootstrapLayoutUsesOnlyRoleCredentialVolumes(t *testing.T) {
	set := monitoringSnapshot(t)
	plan, err := set.PlanBootstrap(true)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Options{ClientCert: testInput(t, "synthetic-pem-data"), ClientKey: testInput(t, "synthetic-private-key-data"),
		BrokerTokens: map[string]string{"doppler": testInput(t, "synthetic-token")}}
	cfg.Git.TokenFile = testInput(t, "synthetic-git-read-marker")
	if _, err := makeLayout(set, plan, cfg); err == nil || !strings.Contains(err.Error(), "published") {
		t.Fatalf("placeholder must be rejected, got %v", err)
	}

	for _, role := range []manifest.Instance{plan.Reconciler, plan.Broker} {
		role.Spec.Source.OCI.Digest = "sha256:" + strings.Repeat("a", 64)
	}
	l, err := makeLayout(set, plan, cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Every credential, the provider token included, belongs to the
	// reconciler. The broker receives none.
	if len(l.files[0]) != 4 || len(l.files[1]) != 0 {
		t.Fatalf("unexpected input assignment: %d reconciler, %d broker", len(l.files[0]), len(l.files[1]))
	}
	d := deployment{layout: l}
	d.commands(cfg, set, strings.Repeat("b", 64))
	reconciler := d.layout.roles[0]
	broker := d.layout.roles[1]
	for _, volume := range []string{"ops-reconcile-keys", "ops-broker-keys"} {
		if mount := reconciler.Devices[volume]; mount["readonly"] != "true" || mount["path"] != credentialTarget+"/"+volume {
			t.Fatalf("reconciler must mount %s read only under its credential root, got %v", volume, mount)
		}
		if _, found := broker.Devices[volume]; found {
			t.Fatalf("credential volume %s was attached to the broker", volume)
		}
	}
	if !strings.HasSuffix(reconciler.Config["oci.entrypoint"], " -credentials-dir "+credentialTarget) {
		t.Fatalf("reconciler does not name its credential root last: %s", reconciler.Config["oci.entrypoint"])
	}
	if got := broker.Devices["eth0"]["network"]; got != "monitoring-net" {
		t.Fatalf("wrong assigned network: %s", got)
	}
	for _, role := range d.layout.roles {
		command := role.Config["oci.entrypoint"]
		for _, files := range l.files {
			for _, file := range files {
				if strings.Contains(command, string(file.data)) {
					t.Fatal("bootstrap included a credential value in an entrypoint")
				}
			}
		}
	}
}

func TestRPCBootstrapLayout(t *testing.T) {
	set := monitoringSnapshot(t)
	plan, err := set.PlanBootstrap(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []manifest.Instance{plan.Reconciler, plan.Broker} {
		role.Spec.Source.OCI.Digest = "sha256:" + strings.Repeat("a", 64)
	}
	cfg := Options{ClientCert: testInput(t, "synthetic-pem-data"), ClientKey: testInput(t, "synthetic-key-data"), BrokerTokens: map[string]string{"doppler": testInput(t, "synthetic-token")}}
	cfg.Git.TokenFile = testInput(t, "synthetic-git-token")
	l, err := makeLayout(set, plan, cfg)
	if err != nil {
		t.Fatal(err)
	}
	d := deployment{layout: l}
	d.commands(cfg, set, strings.Repeat("b", 64))
	for i, role := range d.layout.roles {
		for _, name := range []string{"ops-policy", "ops-broker-ack"} {
			if _, ok := role.Devices[name]; ok {
				t.Fatal("legacy IPC volume in RPC bootstrap")
			}
		}
		device := role.Devices[brokerControlVolume]
		want := "true"
		if i == 1 {
			want = "false"
		}
		if device["readonly"] != want || device["path"] != "/ops-broker-control" || !strings.Contains(role.Config["oci.entrypoint"], "-control-dir /ops-broker-control") {
			t.Fatalf("wrong RPC role configuration: %d", i)
		}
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
	if edited("providers.yaml", "key: git-token}", "key: git-token-2}") == original {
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

func TestTCPControlOptionsValidationAndWorkloadIsolation(t *testing.T) {
	deployment, member := uuid.New(), uuid.New()
	pin := strings.Repeat("a", 64)
	valid := &TCPControlOptions{
		Member:             member,
		ListenAddress:      "10.0.0.10:8443",
		ConnectURL:         "https://10.0.0.10:8443",
		BrokerCertPath:     "/ops-control-tls/broker.crt",
		BrokerKeyPath:      "/ops-control-tls/broker.key",
		ReconcilerCertPath: "/ops-control-tls/reconciler.crt",
		ReconcilerKeyPath:  "/ops-control-tls/reconciler.key",
		CAPath:             "/ops-control-tls/ca.crt",
		BrokerPins:         []string{pin},
		ReconcilerPins:     []string{strings.Repeat("b", 64)},
	}
	if err := valid.validate(deployment); err != nil {
		t.Fatalf("expected valid TCPControlOptions, got %v", err)
	}
	// Reject plaintext connect URL.
	badPlain := *valid
	badPlain.ConnectURL = "http://10.0.0.10:8443"
	if err := badPlain.validate(deployment); err == nil {
		t.Fatal("accepted plaintext ConnectURL in bootstrap TCPControlOptions")
	}
	// Reject control TLS credentials placed under workload socket mount.
	badLeak := *valid
	badLeak.BrokerKeyPath = "/ops-socket/broker.key"
	if err := badLeak.validate(deployment); err == nil {
		t.Fatal("accepted control TLS key under /ops-socket")
	}
	// Reject wildcard listen address.
	badWildcard := *valid
	badWildcard.ListenAddress = "0.0.0.0:8443"
	if err := badWildcard.validate(deployment); err == nil {
		t.Fatal("accepted unspecified listen IP in bootstrap TCPControlOptions")
	}
}

func TestBootstrapWiresCertStorageAndBrokerExport(t *testing.T) {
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
	recExport := reconciler.Devices[certExportVolume]
	if recExport["path"] != "/ops-cert-export" || recExport["readonly"] != "false" {
		t.Fatalf("reconciler must mount ops-cert-export read-write, got %v", recExport)
	}
	if !strings.Contains(reconciler.Config["oci.entrypoint"], "-cert-storage-dir /ops-certs -cert-export-dir /ops-cert-export") {
		t.Fatalf("reconciler missing cert flags: %s", reconciler.Config["oci.entrypoint"])
	}
	if strings.Contains(reconciler.Config["oci.entrypoint"], "-acme-ca") || strings.Contains(reconciler.Config["oci.entrypoint"], "-acme-email") {
		t.Fatalf("unexpected ACME override flags when unset: %s", reconciler.Config["oci.entrypoint"])
	}

	if _, leaked := broker.Devices[certStorageVolume]; leaked {
		t.Fatal("broker must never mount reconciler-private ops-certs volume")
	}
	brokerExport := broker.Devices[certExportVolume]
	if brokerExport["path"] != "/ops-cert-export" || brokerExport["readonly"] != "true" {
		t.Fatalf("broker must mount ops-cert-export read-only, got %v", brokerExport)
	}
	if !strings.Contains(broker.Config["oci.entrypoint"], "-cert-export-dir /ops-cert-export") {
		t.Fatalf("broker missing cert export flag: %s", broker.Config["oci.entrypoint"])
	}

	if strings.Contains(reconciler.Config["oci.entrypoint"], "-cluster-member") {
		t.Fatalf("unexpected member scope: %s", reconciler.Config["oci.entrypoint"])
	}
	scoped := cfg
	scoped.ClusterMember = "node-b"
	d3 := deployment{layout: l}
	d3.commands(scoped, set, strings.Repeat("b", 64))
	if entry := d3.layout.roles[0].Config["oci.entrypoint"]; !strings.Contains(entry, "-cluster-member node-b ") ||
		!strings.HasSuffix(entry, "-credentials-dir "+credentialTarget) {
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

	// Verify credential volumes cannot collide with ops-certs or ops-cert-export.
	for _, reserved := range []string{certStorageVolume, certExportVolume} {
		colliding := monitoringSnapshotWith(t, map[string]func(string) string{"providers.yaml": func(doc string) string {
			return strings.ReplaceAll(doc, "ops-broker-keys", reserved)
		}})
		plan2, err := colliding.PlanBootstrap(true)
		if err != nil {
			t.Fatal(err)
		}
		for _, role := range []manifest.Instance{plan2.Reconciler, plan2.Broker} {
			role.Spec.Source.OCI.Digest = "sha256:" + strings.Repeat("a", 64)
		}
		if _, err := makeLayout(colliding, plan2, cfg); err == nil {
			t.Fatalf("expected collision with reserved volume %s to fail", reserved)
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

// A deployment bootstrapped with the credential form that ADR-040 removed
// keeps its role layout once its Git revision declares the same files with a
// ManagementConfiguration: the same files are staged and the role commands
// and devices are identical apart from the management identity.
func TestBootstrapLayoutFromManagementConfiguration(t *testing.T) {
	const legacyProviders = `apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: reconcile-files}
spec:
  type: localFile
  localFile: {volume: ops-reconcile-keys, directory: private, uid: 65532, gid: 65532}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: broker-files}
spec:
  type: localFile
  localFile: {volume: ops-broker-keys, directory: private, uid: 65532, gid: 65532}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: doppler}
spec:
  type: doppler
  doppler: {project: monitoring, config: example, tokenRef: {provider: broker-files, key: doppler-token}}
`
	const legacyCredentials = `  credentials:
    incusClientCertificate: {provider: reconcile-files, key: incus-client.crt}
    incusClientKey: {provider: reconcile-files, key: incus-client.key}
    gitToken: {provider: reconcile-files, key: git-token}
`
	managed := monitoringSnapshot(t)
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
		switch entry.Name() {
		case "providers.yaml":
			data = []byte(legacyProviders)
		case "management.yaml":
			data = []byte(strings.Replace(string(data), "  brokerProviders: [doppler]\n",
				"  brokerProviders: [doppler]\n"+legacyCredentials, 1))
		}
		docs = append(docs, bytes.NewReader(data))
	}
	legacy, err := manifest.DecodeRemovedCredentialForm("", docs...)
	if err != nil || legacy.IncusOps.Spec.Credentials == nil {
		t.Fatalf("legacy form of the example: %v", err)
	}
	if managed.ManagementConfiguration == nil || managed.IncusOps.Spec.Credentials != nil {
		t.Fatal("the example does not declare a ManagementConfiguration")
	}
	cfg := Options{ClientCert: testInput(t, "synthetic-pem-data"), ClientKey: testInput(t, "synthetic-private-key-data"),
		BrokerTokens: map[string]string{"doppler": testInput(t, "synthetic-token")}}
	cfg.Git.TokenFile = testInput(t, "synthetic-git-read-marker")
	layout := func(set manifest.Set) (layout, []string) {
		plan, err := set.PlanBootstrap(true)
		if err != nil {
			t.Fatal(err)
		}
		for _, role := range []manifest.Instance{plan.Reconciler, plan.Broker} {
			role.Spec.Source.OCI.Digest = "sha256:" + strings.Repeat("a", 64)
		}
		l, err := makeLayout(set, plan, cfg)
		if err != nil {
			t.Fatal(err)
		}
		d := deployment{layout: l, identity: "identity"}
		d.commands(cfg, set, strings.Repeat("b", 64))
		var commands []string
		for _, role := range d.layout.roles {
			commands = append(commands, role.Config["oci.entrypoint"])
		}
		return d.layout, commands
	}
	want, wantCommands := layout(legacy)
	got, gotCommands := layout(managed)
	if !slices.Equal(gotCommands, wantCommands) {
		t.Fatalf("role commands differ:\n got %q\nwant %q", gotCommands, wantCommands)
	}
	for role := range want.roles {
		if !maps.EqualFunc(got.roles[role].Devices, want.roles[role].Devices, maps.Equal) {
			t.Fatalf("role %d devices differ:\n got %v\nwant %v", role, got.roles[role].Devices, want.roles[role].Devices)
		}
		targets := func(files []stagedFile) []string {
			var result []string
			for _, file := range files {
				result = append(result, file.target()+"="+string(file.data))
			}
			slices.Sort(result)
			return result
		}
		if !slices.Equal(targets(got.files[role]), targets(want.files[role])) {
			t.Fatalf("role %d staged files differ: %v, %v", role, targets(got.files[role]), targets(want.files[role]))
		}
	}
}

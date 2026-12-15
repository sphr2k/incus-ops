package management

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
	"github.com/sphr2k/incus-ops/internal/manifest"
)

// legacyReconciler is a reconciler of a deployment that declares its
// credentials in the legacy form on the volume ops-inputs.
func legacyReconciler(t *testing.T, owner uuid.UUID) (api.DevicesMap, []string, manifest.Set) {
	t.Helper()
	set := decodeSet(t, managementYAML("bridge", ""))
	argv := []string{incusapi.BootstrapBinary, "reconcile", "run", "-management-identity", strings.Repeat("a", 64),
		"-client-cert", "/ops-credentials/ops-inputs/management/client.crt",
		"-client-key", "/ops-credentials/ops-inputs/management/client.key", "-credentials-dir", "/ops-credentials"}
	devices := api.DevicesMap{
		"root":              {"type": "disk", "path": "/", "pool": "local"},
		"eth0":              {"type": "nic", "network": "bridge", "name": "eth0"},
		"ops-journal":       {"type": "disk", "path": "/ops-journal", "pool": "local", "source": "ops-journal"},
		"ops-inputs":        credentialDevice("local", "ops-inputs"),
		"ops-broker-inputs": credentialDevice("local", "ops-broker-inputs"),
	}
	return devices, argv, set
}

// The migration moves the reconciler to the fixed layout, is idempotent, and
// restores the legacy form that the declaration reproduces.
func TestFixedCredentialLayoutMigratesAndRestoresLegacyForm(t *testing.T) {
	owner := uuid.New()
	devices, argv, set := legacyReconciler(t, owner)
	legacyArgv, legacyDevices := slices.Clone(argv), maps.Clone(devices)

	migratedArgv, migrated, err := migrateCredentials("reconcile", argv, devices, set)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{incusapi.BootstrapBinary, "reconcile", "run", "-management-identity", strings.Repeat("a", 64),
		"-client-cert", "/ops-credentials/incus-client.crt", "-client-key", "/ops-credentials/incus-client.key",
		"-credentials-dir", "/ops-credentials"}
	if !slices.Equal(migratedArgv, want) {
		t.Fatalf("migrated arguments = %v", migratedArgv)
	}
	if !maps.Equal(migrated[manifest.CredentialsVolume], fixedCredentialDevice("local")) || migrated["ops-inputs"] != nil {
		t.Fatalf("migrated devices = %v", migrated)
	}
	if !slices.Equal(argv, legacyArgv) || !maps.EqualFunc(devices, legacyDevices, maps.Equal) {
		t.Fatal("migration changed its input")
	}

	again, againDevices, err := migrateCredentials("reconcile", migratedArgv, migrated, set)
	if err != nil || !slices.Equal(again, migratedArgv) || !maps.EqualFunc(againDevices, migrated, maps.Equal) {
		t.Fatalf("migrating twice changed the role: %v", err)
	}
	live := &api.Instance{Name: "controller", InstancePut: api.InstancePut{Devices: migrated,
		Config: api.ConfigMap{"oci.entrypoint": shellquoteJoin(migratedArgv)}}}
	if !credentialsMigrated(live, "reconcile", set) {
		t.Fatal("a migrated reconciler is not recognized as migrated")
	}

	restoredArgv, restored, err := restoreLegacyCredentials("reconcile", migratedArgv, migrated, set)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(restoredArgv, legacyArgv) || !maps.EqualFunc(restored, legacyDevices, maps.Equal) {
		t.Fatalf("restore is not the legacy form: %v %v", restoredArgv, restored)
	}
}

// A role hash of an earlier release is taken over the legacy form, so the
// migrated reconciler still hashes as the staged plan did.
func TestFixedCredentialLayoutKeepsRoleHash(t *testing.T) {
	owner := uuid.New()
	devices, argv, set := legacyReconciler(t, owner)
	snapshot, err := manifest.EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	p := Plan{Owner: owner, From: strings.Repeat("a", 64), To: strings.Repeat("b", 64), Snapshot: snapshot}
	before := &api.Instance{Name: "controller", InstancePut: api.InstancePut{Devices: devices,
		Config: api.ConfigMap{"oci.entrypoint": shellquoteJoin(argv), incusapi.BootstrapIdentityKey: p.From,
			incusapi.BootstrapOwnerKey: owner.String()}}}
	hashBefore, err := roleHash(before, p, "reconcile")
	if err != nil {
		t.Fatal(err)
	}
	migratedArgv, migrated, err := migrateCredentials("reconcile", argv, devices, set)
	if err != nil {
		t.Fatal(err)
	}
	after := &api.Instance{Name: "controller", InstancePut: api.InstancePut{Devices: migrated,
		Config: api.ConfigMap{"oci.entrypoint": shellquoteJoin(migratedArgv), incusapi.BootstrapIdentityKey: p.From,
			incusapi.BootstrapOwnerKey: owner.String()}}}
	hashAfter, err := roleHash(after, p, "reconcile")
	if err != nil || hashAfter != hashBefore {
		t.Fatalf("the migration changed the staged role hash: %v", err)
	}
}

// Without the legacy declaration, a migrated role is not restored.
func TestFixedCredentialLayoutRefusesUnknownMounts(t *testing.T) {
	devices, argv, set := legacyReconciler(t, uuid.New())
	if _, _, err := migrateCredentials("reconcile", argv, devices, set); err != nil {
		t.Fatal(err)
	}
	taken := maps.Clone(devices)
	taken[manifest.CredentialsVolume] = map[string]string{"type": "disk", "pool": "local", "source": "ops-other", "path": "/ops-other"}
	if _, _, err := migrateCredentials("reconcile", argv, taken, set); err == nil {
		t.Fatal("a device named ops-credentials with another purpose was replaced")
	}
	missing := slices.Concat(argv[:5], argv[7:])
	if _, _, err := migrateCredentials("reconcile", missing, devices, set); err == nil {
		t.Fatal("a reconciler without a declared Incus credential was migrated")
	}
	if _, _, err := migrateCredentials("reconcile", argv, api.DevicesMap{"eth0": {"type": "nic"}}, set); err == nil {
		t.Fatal("a role without a pool was migrated")
	}
}

// The staged copy reads each legacy file once, publishes the layout, and
// refuses a file that exists with other content.
func TestStageCredentialsCopiesLegacyFilesIntoLayout(t *testing.T) {
	owner := uuid.New()
	devices, argv, set := legacyReconciler(t, owner)
	n := &fakeNative{instances: map[string]*api.Instance{}, owner: owner, published: map[string][]byte{},
		legacy: map[string][]byte{
			"ops-inputs/management/client.crt":       []byte("certificate"),
			"ops-inputs/management/client.key":       []byte("key"),
			"ops-broker-inputs/secrets/broker-token": []byte("doppler"),
		}}
	live := &api.Instance{Name: "controller", InstancePut: api.InstancePut{Devices: devices,
		Config: api.ConfigMap{"oci.entrypoint": shellquoteJoin(argv), "oci.uid": "65532", "oci.gid": "65532"}}}
	p := Plan{Owner: owner, To: strings.Repeat("b", 64)}
	ctx := context.Background()
	if err := stageCredentials(ctx, n, p, set, live); err != nil {
		t.Fatal(err)
	}
	if string(n.published["incus-client.crt"]) != "certificate" || string(n.published["incus-client.key"]) != "key" ||
		string(n.published["providers/broker-files"]) != "doppler" {
		t.Fatalf("layout holds %v", n.published)
	}
	n.legacy["ops-inputs/management/client.key"] = []byte("rotated")
	if err := stageCredentials(ctx, n, p, set, live); err == nil {
		t.Fatal("a collision with another credential was overwritten")
	}
	n.legacy["ops-inputs/management/client.key"] = []byte("key")
	delete(n.legacy, "ops-broker-inputs/secrets/broker-token")
	if err := stageCredentials(ctx, n, p, set, live); err == nil {
		t.Fatal("a missing required credential was accepted")
	}
}

func shellquoteJoin(argv []string) string {
	return strings.Join(argv, " ")
}

// legacyRole is the reconciler of a deployment that runs the legacy
// declaration of set: its credential arguments and one mount per legacy
// volume, including the broker providers' token volumes.
func legacyRole(t *testing.T, set manifest.Set) ([]string, api.DevicesMap) {
	t.Helper()
	paths, _, err := legacyCredentials(set)
	if err != nil {
		t.Fatal(err)
	}
	argv := []string{incusapi.BootstrapBinary, "reconcile", "run", "-management-identity", strings.Repeat("a", 64)}
	for _, credential := range fixedCredentials {
		if target, declared := paths[credential.flag]; declared {
			argv = append(argv, credential.flag, target)
		}
	}
	argv = append(argv, credentialsArg, manifest.CredentialsMount)
	devices := api.DevicesMap{"root": {"type": "disk", "path": "/", "pool": "local"}}
	for _, volume := range slices.Concat(set.LegacyCredentialVolumes(), set.ProviderCredentialVolumes()) {
		devices[volume] = credentialDevice("local", volume)
	}
	return argv, devices
}

// assertLegacyMigrates migrates the legacy reconciler of set and checks that it
// ends in the fixed layout, with no legacy mount, and that the legacy form is
// restored exactly.
func assertLegacyMigrates(t *testing.T, set manifest.Set) {
	t.Helper()
	argv, devices := legacyRole(t, set)
	migratedArgv, migrated, err := migrateCredentials("reconcile", argv, devices, set)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if !maps.Equal(migrated[manifest.CredentialsVolume], fixedCredentialDevice("local")) {
		t.Fatalf("the reconciler does not mount the fixed layout: %v", migrated)
	}
	for name, device := range migrated {
		if name != manifest.CredentialsVolume && onCredentialRoot(device) {
			t.Fatalf("legacy mount %s remains after the migration", name)
		}
	}
	if !strings.Contains(strings.Join(migratedArgv, " "), " -client-cert /ops-credentials/incus-client.crt ") {
		t.Fatalf("the migrated arguments name the legacy certificate: %v", migratedArgv)
	}
	restoredArgv, restored, err := restoreLegacyCredentials("reconcile", migratedArgv, migrated, set)
	if err != nil || !slices.Equal(restoredArgv, argv) || !maps.EqualFunc(restored, devices, maps.Equal) {
		t.Fatalf("the legacy form does not restore: %v", err)
	}
}

// A migration whose target declaration moves a credential is refused before
// fencing: the migrated role would not hash as the staged plan.
func TestMigrationRefusesAChangedDeclarationBeforeFencing(t *testing.T) {
	owner := uuid.New()
	devices, argv, set := legacyReconciler(t, owner)
	live := &api.Instance{Name: "controller", InstancePut: api.InstancePut{Devices: devices,
		Config: api.ConfigMap{"oci.entrypoint": shellquoteJoin(argv), incusapi.BootstrapIdentityKey: strings.Repeat("a", 64),
			incusapi.BootstrapOwnerKey: owner.String()}}}
	// The moved target declares the Incus credentials in another directory.
	moved := set
	moved.Providers = slices.Clone(set.Providers)
	for i := range moved.Providers {
		if local := moved.Providers[i].Spec.LocalFile; local != nil && local.Volume == "ops-inputs" {
			relocated := *local
			relocated.Directory = "management2"
			moved.Providers[i].Spec.LocalFile = &relocated
		}
	}
	for _, tc := range []struct {
		name   string
		target manifest.Set
		refuse bool
	}{
		{"the unchanged declaration", set, false},
		{"a moved credential directory", moved, true},
	} {
		snapshot, err := manifest.EncodeSnapshot(tc.target)
		if err != nil {
			t.Fatal(err)
		}
		p := Plan{Owner: owner, From: strings.Repeat("a", 64), To: strings.Repeat("b", 64), Snapshot: snapshot}
		r := role{name: "controller", mode: "reconcile"}
		if r.hash, err = roleHash(live, p, "reconcile"); err != nil {
			t.Fatal(err)
		}
		migrated, migratedDevices, err := migrateCredentials("reconcile", argv, devices, tc.target)
		if err != nil {
			t.Fatal(err)
		}
		if err := migratedRoleMatches(live, p, r, migrated, migratedDevices); (err != nil) != tc.refuse {
			t.Fatalf("%s: refused = %t, want %t: %v", tc.name, err != nil, tc.refuse, err)
		}
	}
}

package management

import (
	"maps"
	"slices"
	"testing"

	"github.com/lxc/incus/v7/shared/api"
)

// Moving the provider credentials is idempotent and exactly reversible, so a
// role hash staged before the cutover identifies the role on either side.
func TestCredentialMoveIsIdempotentAndReversible(t *testing.T) {
	volumes := []string{"ops-token-a", "ops-token-b"}
	state := func(volume string) map[string]string {
		return map[string]string{"type": "disk", "pool": "local", "source": volume, "path": "/ops-state"}
	}
	before := map[string]struct {
		argv    []string
		devices api.DevicesMap
	}{
		"reconcile": {
			[]string{"/ko-app/incus-ops", "reconcile", "run", "-cert-export-dir", "/ops-cert-export", "-management-identity", "id"},
			api.DevicesMap{"ops-journal": state("ops-journal"), "ops-inputs": credentialDevice("local", "ops-inputs")},
		},
		"broker": {
			[]string{"/ko-app/incus-ops", "broker", "run", "-credentials-dir", "/ops-credentials", "-bootstrap-identity", "id"},
			api.DevicesMap{"ops-broker-state": state("ops-broker-state"),
				"ops-token-a": credentialDevice("local", "ops-token-a"), "ops-token-b": credentialDevice("local", "ops-token-b")},
		},
	}
	same := func(argv []string, devices api.DevicesMap, wantArgv []string, wantDevices api.DevicesMap) bool {
		return slices.Equal(argv, wantArgv) && maps.EqualFunc(devices, wantDevices, maps.Equal)
	}
	for mode, role := range before {
		// A role that was never moved hashes as it is.
		if argv, devices := beforeCredentialMove(mode, role.argv, role.devices, volumes); !same(argv, devices, role.argv, role.devices) {
			t.Fatalf("%s: an unmoved role does not hash as itself: %v %v", mode, argv, devices)
		}
		movedArgv, movedDevices, err := moveCredentials(mode, role.argv, role.devices, volumes)
		if err != nil {
			t.Fatal(err)
		}
		again, againDevices, err := moveCredentials(mode, movedArgv, movedDevices, volumes)
		if err != nil || !same(again, againDevices, movedArgv, movedDevices) {
			t.Fatalf("%s: moving twice changed the role: %v", mode, err)
		}
		if argv, devices := beforeCredentialMove(mode, movedArgv, movedDevices, volumes); !same(argv, devices, role.argv, role.devices) {
			t.Fatalf("%s: a moved role does not hash as before the move:\n%v\n%v", mode, argv, devices)
		}
		for _, volume := range volumes {
			_, mounted := movedDevices[volume]
			if mounted != (mode == "reconcile") {
				t.Fatalf("%s: credential volume %s mounted = %t after the move", mode, volume, mounted)
			}
		}
		if got := namesCredentialRoot(movedArgv); got != (mode == "reconcile") {
			t.Fatalf("%s: names its credential root = %t", mode, got)
		}
		if len(role.devices) == len(movedDevices) && mode == "broker" {
			t.Fatal("broker kept its credential mounts")
		}
	}

	// The move refuses a role it cannot change safely.
	reconcile := before["reconcile"]
	taken := cloneDevices(reconcile.devices)
	taken["ops-token-a"] = state("ops-token-a")
	if _, _, err := moveCredentials("reconcile", reconcile.argv, taken, volumes); err == nil {
		t.Fatal("a device name taken by another mount was overwritten")
	}
	elsewhere := append(slices.Clone(reconcile.argv[:3]), "-credentials-dir", "/elsewhere", "-management-identity", "id")
	if _, _, err := moveCredentials("reconcile", elsewhere, reconcile.devices, volumes); err == nil {
		t.Fatal("a reconciler with another credential root was rewritten")
	}
	if _, _, err := moveCredentials("reconcile", reconcile.argv, api.DevicesMap{}, volumes); err == nil {
		t.Fatal("a role without management volumes was changed")
	}

	// The moved volume goes to the pool of the bootstrap volumes, also when
	// another mount on a different pool sorts first.
	elsewherePool := cloneDevices(reconcile.devices)
	elsewherePool["incus-metrics"] = map[string]string{"type": "disk", "pool": "metrics", "source": "node-metrics", "path": "/ops-incus-metrics"}
	_, moved, err := moveCredentials("reconcile", reconcile.argv, elsewherePool, volumes)
	if err != nil || moved["ops-token-a"]["pool"] != "local" {
		t.Fatalf("credential volume was mounted from pool %q, %v", moved["ops-token-a"]["pool"], err)
	}
}

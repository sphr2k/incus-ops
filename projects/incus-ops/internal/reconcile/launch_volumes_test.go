//go:build linux || darwin

package reconcile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/incus-ops/internal/journal"
)

func TestLaunchVolumePublishesImmutablePerBindingContract(t *testing.T) {
	directory := t.TempDir()
	volumes, err := OpenLaunchVolumes(LaunchConfig{Pool: "test", Wrapper: "wrapper", Contracts: "contracts", Sockets: "sockets", ContractDir: directory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = volumes.Close() })
	data := []byte("synthetic contract fixture")
	launch := journal.Launch{BindingID: "b-" + strings.Repeat("a", 32), Contract: journal.Hash(data)}
	if err := volumes.publish(t.Context(), launch, data); err != nil {
		t.Fatal(err)
	}
	if err := volumes.publish(t.Context(), launch, data); err != nil {
		t.Fatal("an identical retry failed")
	}
	path := filepath.Join(directory, contractDirectory(launch), contractFile)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0444 {
		t.Fatal("contract is unavailable or writable")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("external change"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := volumes.publish(t.Context(), launch, data); !errors.Is(err, ErrLaunch) {
		t.Fatal("an existing contract was silently replaced")
	}
	forged := launch
	forged.BindingID = "b-" + strings.Repeat("b", 32)
	if err := os.Symlink(filepath.Dir(path), filepath.Join(directory, contractDirectory(forged))); err != nil {
		t.Fatal(err)
	}
	if err := volumes.publish(t.Context(), forged, data); !errors.Is(err, ErrLaunch) {
		t.Fatal("a symlink selected another binding directory")
	}
}

func TestWrapperSelectionPreservesLegacyLaunchAndIsolatesVersionedInit(t *testing.T) {
	volumes := &LaunchVolumes{cfg: LaunchConfig{Wrapper: "ops-launch-wrapper"}}
	legacy := journal.Launch{}
	if mount := volumes.devices(legacy)["ops-init"]; mount["source"] != "ops-launch-wrapper" ||
		mount["path"] != "/ops-init" || mount["readonly"] != "true" || launchCommand(legacy) != wrapperCommand {
		t.Fatalf("legacy launch changed: %#v %q", mount, launchCommand(legacy))
	}
	split := journal.Launch{Wrapper: journal.Hash([]byte("dedicated init"))}
	if mount := volumes.devices(split)["ops-init"]; mount["source"] != "ops-launch-wrapper/init-"+string(split.Wrapper) ||
		mount["path"] != "/ops-init" || mount["readonly"] != "true" ||
		launchCommand(split) != "/ops-init/incus-ops-init init -contract /ops-launch/contract.json" {
		t.Fatalf("versioned init is not isolated: %#v %q", mount, launchCommand(split))
	}
}

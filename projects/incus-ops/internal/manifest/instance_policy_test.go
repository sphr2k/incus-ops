package manifest

import (
	"fmt"
	"strings"
	"testing"
)

func TestInstancePolicyVersions(t *testing.T) {
	for _, test := range []struct {
		version, extra, power, health string
		restart                       bool
	}{
		{Version, "", "Unmanaged", "", false},
		{InstanceVersion, "", "Running", "Instance", true},
		{InstanceVersion, "  powerState: Stopped\n", "Stopped", "Instance", true},
		{InstanceVersion, "  powerState: Unmanaged\n  restartOnCrash: false\n  health: {mode: Disabled}\n", "Unmanaged", "Disabled", false},
	} {
		raw := fmt.Sprintf("apiVersion: %s\nkind: Instance\nmetadata: {name: service, project: example}\nspec:\n  incus: {type: container}\n%s", test.version, test.extra)
		set, err := Decode("", strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := EncodeSnapshot(set)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := DecodeSnapshot(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range []InstanceSpec{set.Instances[0].Spec, restored.Instances[0].Spec} {
			mode := ""
			if spec.Health != nil {
				mode = spec.Health.Mode
			}
			restart := spec.RestartOnCrash != nil && *spec.RestartOnCrash
			if spec.PowerState != test.power || mode != test.health || restart != test.restart {
				t.Fatalf("power=%q health=%q restart=%t for %s", spec.PowerState, mode, restart, test.version)
			}
		}
	}
}

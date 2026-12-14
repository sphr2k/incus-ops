package manifest

import (
	"fmt"
	"strings"
	"testing"
)

func TestInstancePolicyVersions(t *testing.T) {
	for _, test := range []struct {
		version, extra, power, health string
	}{
		{Version, "", "Unmanaged", ""},
		{InstanceVersion, "", "Running", "Instance"},
		{InstanceVersion, "  powerState: Stopped\n", "Stopped", "Instance"},
		{InstanceVersion, "  powerState: Unmanaged\n  health: {mode: Disabled}\n", "Unmanaged", "Disabled"},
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
			if spec.PowerState != test.power || mode != test.health {
				t.Fatalf("power=%q health=%q for %s", spec.PowerState, mode, test.version)
			}
		}
	}
}

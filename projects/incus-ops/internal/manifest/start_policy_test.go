package manifest

import "testing"

func TestLifecycleStartPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, fields, power, start, restart string
		invalid                             bool
	}{
		{name: "running", fields: "  powerState: Running\n", power: "Running", start: "true", restart: "true"},
		{name: "stopped", fields: "  powerState: Stopped\n  autoRestart: false\n", power: "Stopped", start: "false", restart: "false"},
		{name: "unmanaged default", power: "Unmanaged", start: "false", restart: "false"},
		{name: "unmanaged host start", fields: "  autoStart: true\n", power: "Unmanaged", start: "true", restart: "false"},
		{name: "unmanaged crash restart", fields: "  autoRestart: true\n", power: "Unmanaged", start: "false", restart: "true"},
		{name: "legacy opt out", fields: "  powerState: Running\n  restartOnCrash: false\n", power: "Unmanaged", start: "false", restart: "false"},
		{name: "legacy opt in", fields: "  powerState: Running\n  restartOnCrash: true\n", power: "Running", start: "true", restart: "true"},
		{name: "contradictory running", fields: "  powerState: Running\n  autoStart: false\n", invalid: true},
		{name: "contradictory stopped", fields: "  powerState: Stopped\n  autoRestart: true\n", invalid: true},
		{name: "mixed legacy and current", fields: "  restartOnCrash: true\n  autoRestart: false\n", invalid: true},
		{name: "raw false", fields: "    config: {boot.autorestart: 'false'}\n", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set, err := DecodeFiles("", [][]byte{lifecycleManifest(LifecycleVersion, "app", "container", tc.fields)})
			if tc.invalid {
				if err == nil {
					t.Fatal("invalid start policy was accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			raw, err := EncodeSnapshot(set)
			if err != nil {
				t.Fatal(err)
			}
			restored, err := DecodeSnapshot(raw)
			if err != nil {
				t.Fatal(err)
			}
			for _, candidate := range []Set{set, restored} {
				spec := candidate.Instances[0].Spec
				if spec.PowerState != tc.power || spec.RestartOnCrash != nil || spec.Incus.Config == nil {
					t.Fatalf("unexpected normalized power policy: %+v", spec)
				}
				config := *spec.Incus.Config
				if config["boot.autostart"] != tc.start || config["boot.autorestart"] != tc.restart {
					t.Fatalf("native options: got %q/%q, want %s/%s", config["boot.autostart"], config["boot.autorestart"], tc.start, tc.restart)
				}
			}
		})
	}
}

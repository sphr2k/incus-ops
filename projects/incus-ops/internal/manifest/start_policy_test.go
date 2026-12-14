package manifest

import (
	"fmt"
	"strings"
	"testing"
)

var startPolicyOCI = `source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo/app@sha256:` +
	strings.Repeat("a", 64) + `"}`

// startPolicyManifest renders one Instance with an inline OCI source. The spec
// fields are indented two spaces and come before the incus block.
func startPolicyManifest(version, spec string) string {
	return fmt.Sprintf("apiVersion: %s\nkind: Instance\nmetadata: {name: app, project: example}\nspec:\n%s  incus: {type: container, %s}\n", version, spec, startPolicyOCI)
}

func TestStartPolicyMatrix(t *testing.T) {
	for _, tc := range []struct {
		name, version, spec   string
		power, start, restart string
	}{
		{"running fixes both on", LifecycleVersion, "  powerState: Running\n", "Running", "true", "true"},
		{"running v1alpha2 fixes both on", InstanceVersion, "", "Running", "true", "true"},
		{"stopped fixes both off", LifecycleVersion, "  powerState: Stopped\n", "Stopped", "false", "false"},
		{"stopped accepts matching false", LifecycleVersion, "  powerState: Stopped\n  autoStart: false\n  autoRestart: false\n", "Stopped", "false", "false"},
		{"unmanaged defaults off", LifecycleVersion, "  powerState: Unmanaged\n", "Unmanaged", "", ""},
		{"unmanaged host start only", LifecycleVersion, "  powerState: Unmanaged\n  autoStart: true\n", "Unmanaged", "true", "false"},
		{"unmanaged crash restart only", LifecycleVersion, "  powerState: Unmanaged\n  autoRestart: true\n", "Unmanaged", "false", "true"},
		{"unmanaged explicit false", LifecycleVersion, "  powerState: Unmanaged\n  autoStart: false\n  autoRestart: false\n", "Unmanaged", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set, err := Decode("", strings.NewReader(startPolicyManifest(tc.version, tc.spec)))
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
			for _, candidate := range []Set{set, restored} {
				spec := candidate.Instances[0].Spec
				if spec.PowerState != tc.power {
					t.Fatalf("powerState = %q, want %q", spec.PowerState, tc.power)
				}
				var start, restart string
				if spec.Incus.Config != nil {
					start, restart = (*spec.Incus.Config)["boot.autostart"], (*spec.Incus.Config)["boot.autorestart"]
				}
				if start != tc.start || restart != tc.restart {
					t.Fatalf("boot.autostart/autorestart = %q/%q, want %q/%q", start, restart, tc.start, tc.restart)
				}
			}
		})
	}
}

func TestStartPolicyRejections(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
	}{
		{"running with autoStart false", startPolicyManifest(LifecycleVersion, "  powerState: Running\n  autoStart: false\n")},
		{"running with autoRestart false", startPolicyManifest(LifecycleVersion, "  powerState: Running\n  autoRestart: false\n")},
		{"stopped with autoRestart true", startPolicyManifest(LifecycleVersion, "  powerState: Stopped\n  autoRestart: true\n")},
		{"stopped with autoStart true", startPolicyManifest(LifecycleVersion, "  powerState: Stopped\n  autoStart: true\n")},
		{"autoStart on v1alpha2", startPolicyManifest(InstanceVersion, "  autoStart: true\n")},
		{"autoRestart on v1alpha2", startPolicyManifest(InstanceVersion, "  powerState: Unmanaged\n  autoRestart: false\n")},
		{"autoStart on v1alpha1", startPolicyManifest(Version, "  autoStart: true\n")},
		{"restartOnCrash removed on v1alpha2", startPolicyManifest(InstanceVersion, "  restartOnCrash: false\n")},
		{"restartOnCrash removed on v1alpha3", startPolicyManifest(LifecycleVersion, "  powerState: Unmanaged\n  restartOnCrash: true\n")},
		{"raw boot.autostart false", fmt.Sprintf("apiVersion: %s\nkind: Instance\nmetadata: {name: app, project: example}\nspec:\n  powerState: Unmanaged\n  incus: {type: container, config: {boot.autostart: 'false'}, %s}\n", LifecycleVersion, startPolicyOCI)},
		{"raw boot.autorestart false on v1alpha2", fmt.Sprintf("apiVersion: %s\nkind: Instance\nmetadata: {name: app, project: example}\nspec:\n  powerState: Stopped\n  incus: {type: container, config: {boot.autorestart: 'false'}, %s}\n", InstanceVersion, startPolicyOCI)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Decode("", strings.NewReader(tc.raw)); err == nil {
				t.Fatalf("accepted:\n%s", tc.raw)
			}
		})
	}
}

// A secret-bound Unmanaged instance keeps both native switches off, so authored
// switches are rejected. The binding exists only after compilation, so the
// rule is checked there. An instance whose configuration carries no secret
// keeps the authored options.
func TestStartPolicyRejectsOnlySecretBoundUnmanagedSwitches(t *testing.T) {
	on := true
	for _, test := range []struct {
		name          string
		static        bool
		start, reboot *bool
		rejected      bool
	}{
		{name: "secret-bound with autoStart", start: &on, rejected: true},
		{name: "secret-bound with autoRestart", reboot: &on, rejected: true},
		{name: "static configuration with autoStart", static: true, start: &on},
		{name: "static configuration with autoRestart", static: true, reboot: &on},
	} {
		t.Run(test.name, func(t *testing.T) {
			set := boundOCIInstanceForPreStart(nil)
			set.Instances[0].APIVersion = LifecycleVersion
			set.Instances[0].Spec.PowerState = "Unmanaged"
			set.Instances[0].Spec.AutoStart = test.start
			set.Instances[0].Spec.AutoRestart = test.reboot
			if test.static {
				value := "plain"
				set.Configurations[0].Spec = ConfigurationSpec{Env: map[string]EnvProjection{"PLAIN": {Value: &value}}}
			}
			err := validatePreStartSet(&set)
			if test.rejected {
				if err == nil || !strings.Contains(err.Error(), "secret-bound Unmanaged cannot set autoStart or autoRestart") {
					t.Fatalf("expected rejection, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unbound authored switch rejected: %v", err)
			}
		})
	}
}

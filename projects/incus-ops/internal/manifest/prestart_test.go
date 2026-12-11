package manifest

import (
	"strings"
	"testing"

	"github.com/lxc/incus/v7/shared/api"
)

func boundOCIInstanceForPreStart(steps []PreStartStep) Set {
	arch := "x86_64"
	return Set{
		Project: &Project{
			APIVersion: Version,
			Kind:       ProjectKind,
			Metadata:   Metadata{Name: "demo"},
			Spec:       ProjectSpec{Incus: ProjectFields{}},
		},
		Providers: []SecretProvider{{
			APIVersion: Version,
			Kind:       SecretProviderKind,
			Metadata:   Metadata{Project: "demo", Name: "doppler"},
			Spec: SecretProviderSpec{
				Type: "doppler",
				Doppler: &DopplerSpec{
					Project: "demo",
					Config:  "prd",
					TokenRef: &DirectSecretRef{
						Provider: "local-token",
						Key:      "token",
					},
				},
			},
		}, {
			APIVersion: Version,
			Kind:       SecretProviderKind,
			Metadata:   Metadata{Project: "demo", Name: "local-token"},
			Spec: SecretProviderSpec{
				Type: "localFile",
				LocalFile: &LocalFileSpec{
					Volume:    "ops-doppler-token",
					Directory: "doppler",
					UID:       65532,
					GID:       65532,
				},
			},
		}},
		Configurations: []Configuration{{
			APIVersion: Version,
			Kind:       ConfigurationKind,
			Metadata:   Metadata{Project: "demo", Name: "app-cfg"},
			Spec: ConfigurationSpec{
				Env: map[string]EnvProjection{
					"APP_TOKEN": {
						ValueFrom: &ValueFrom{
							SecretRef: &DirectSecretRef{Provider: "doppler", Key: "APP_TOKEN"},
						},
					},
				},
			},
		}},
		Instances: []Instance{{
			APIVersion: InstanceVersion,
			Kind:       InstanceKind,
			Metadata:   Metadata{Project: "demo", Name: "app"},
			Spec: InstanceSpec{
				ConfigurationRefs: []NamedReference{{Name: "app-cfg"}},
				PreStart:          steps,
				Incus: InstanceFields{
					Architecture: &arch,
					Type:         api.InstanceTypeContainer,
					Source:       &ImageSource{Type: "image", Protocol: "oci", Server: "https://ghcr.io", Alias: "example/app:v1"},
				},
			},
		}},
	}
}

func validatePreStartSet(set *Set) error {
	for i := range set.Instances {
		if err := set.Instances[i].Spec.normalize(false, false); err != nil {
			return err
		}
	}
	return set.validate(nil, false)
}

func TestPreStartNormalizationAndDefaults(t *testing.T) {
	passFalse := false
	set := boundOCIInstanceForPreStart([]PreStartStep{
		{
			Name:            "certgen",
			Argv:            []string{"envoy-gateway", "certgen", "--local", "--config-home", "/var/lib/envoy-gateway"},
			WorkingDir:      "/var/lib/envoy-gateway",
			UnlessExists:    "/var/lib/envoy-gateway/certs/envoy-gateway/tls.crt",
			Env:             map[string]string{"HOME": "/var/lib/envoy-gateway"},
			PassWorkloadEnv: &passFalse,
		},
		{
			Name:         "seed",
			Argv:         []string{"/usr/bin/seed"},
			OnlyIfExists: "/etc/app/seed.yaml",
			Timeout:      "1m",
		},
	})
	if err := validatePreStartSet(&set); err != nil {
		t.Fatalf("expected valid preStart set, got: %v", err)
	}
	got := set.Instances[0].Spec.PreStart
	if got[0].Timeout != "30s" {
		t.Fatalf("expected default timeout 30s, got %q", got[0].Timeout)
	}
	if got[1].Timeout != "1m0s" {
		t.Fatalf("expected normalized timeout 1m0s, got %q", got[1].Timeout)
	}
}

func TestPreStartValidationRejectsInvalidSpecs(t *testing.T) {
	cases := []struct {
		name  string
		steps []PreStartStep
		want  string
	}{
		{
			name:  "duplicate step name",
			steps: []PreStartStep{{Name: "init", Argv: []string{"/bin/true"}}, {Name: "init", Argv: []string{"/bin/true"}}},
			want:  "unique canonical names",
		},
		{
			name:  "empty argv",
			steps: []PreStartStep{{Name: "init"}},
			want:  "1..64 argv",
		},
		{
			name:  "relative unlessExists",
			steps: []PreStartStep{{Name: "init", Argv: []string{"/bin/true"}, UnlessExists: "relative/path"}},
			want:  "unlessExists must be a canonical absolute path",
		},
		{
			name:  "relative workingDir",
			steps: []PreStartStep{{Name: "init", Argv: []string{"/bin/true"}, WorkingDir: "../bad"}},
			want:  "workingDir must be a canonical absolute path",
		},
		{
			name:  "identical unlessExists and onlyIfExists",
			steps: []PreStartStep{{Name: "init", Argv: []string{"/bin/true"}, UnlessExists: "/var/lib/a", OnlyIfExists: "/var/lib/a"}},
			want:  "must not be identical",
		},
		{
			name:  "timeout too large",
			steps: []PreStartStep{{Name: "init", Argv: []string{"/bin/true"}, Timeout: "10m"}},
			want:  "between 1s and 90s",
		},
		{
			name:  "sub-second timeout",
			steps: []PreStartStep{{Name: "init", Argv: []string{"/bin/true"}, Timeout: "1500ms"}},
			want:  "whole-second duration",
		},
		{
			name:  "total timeout exceeds 90s",
			steps: []PreStartStep{{Name: "a", Argv: []string{"/bin/true"}, Timeout: "60s"}, {Name: "b", Argv: []string{"/bin/true"}, Timeout: "31s"}},
			want:  "total preStart timeout",
		},
		{
			name:  "invalid env key",
			steps: []PreStartStep{{Name: "init", Argv: []string{"/bin/true"}, Env: map[string]string{"BAD=KEY": "1"}}},
			want:  "invalid key or value",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set := boundOCIInstanceForPreStart(tc.steps)
			err := validatePreStartSet(&set)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestPreStartRequiresBoundConfigurationAndOCI(t *testing.T) {
	// Unbound OCI instance (no configurationRefs) must be rejected.
	set := boundOCIInstanceForPreStart([]PreStartStep{{Name: "init", Argv: []string{"/bin/true"}}})
	set.Instances[0].Spec.ConfigurationRefs = nil
	if err := validatePreStartSet(&set); err == nil || !strings.Contains(err.Error(), "broker-bound Configuration") {
		t.Fatalf("expected unbound preStart to fail, got %v", err)
	}

	// Static-only Configuration (no secret/certificate binding) must be rejected.
	setStatic := boundOCIInstanceForPreStart([]PreStartStep{{Name: "init", Argv: []string{"/bin/true"}}})
	val := "plain"
	setStatic.Configurations[0].Spec = ConfigurationSpec{
		Env: map[string]EnvProjection{"PLAIN": {Value: &val}},
	}
	if err := validatePreStartSet(&setStatic); err == nil || !strings.Contains(err.Error(), "broker-bound Configuration") {
		t.Fatalf("expected static-only preStart to fail, got %v", err)
	}

	// Non-OCI container must be rejected.
	setNonOCI := boundOCIInstanceForPreStart([]PreStartStep{{Name: "init", Argv: []string{"/bin/true"}}})
	setNonOCI.Instances[0].Spec.Incus.Source = &ImageSource{Type: "image", Fingerprint: strings.Repeat("a", 64)}
	if err := validatePreStartSet(&setNonOCI); err == nil || !strings.Contains(err.Error(), "OCI container") {
		t.Fatalf("expected non-OCI preStart to fail, got %v", err)
	}
}

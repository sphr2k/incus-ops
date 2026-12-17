package manifest

import (
	"strings"
	"testing"
)

func certificateProjection() FileProjection {
	return FileProjection{ValueFrom: &ValueFrom{CertificateRef: &CertificateRef{Name: "edge", Part: "Chain"}}}
}

func TestSecretTargetWarningsNameTargetsOutsideShm(t *testing.T) {
	value := "x"
	set := Set{Configurations: []Configuration{{
		Metadata: Metadata{Name: "app", Project: "demo"},
		Spec: ConfigurationSpec{Files: map[string]FileProjection{
			"/etc/app/tls/tls.crt": certificateProjection(),
			"/dev/shm/app/tls.crt": certificateProjection(),
			"/etc/app/plain.conf":  {Value: &value},
			"/etc/app/tree": {Tree: map[string]TreeEntry{
				"key.pem": {ValueFrom: &ValueFrom{SecretRef: &DirectSecretRef{Provider: "p", Key: "k"}}},
			}},
		}},
	}}}

	got := set.SecretTargetWarnings()
	if len(got) != 2 {
		t.Fatalf("got %d warnings, want 2: %v", len(got), got)
	}
	for _, want := range []string{"/etc/app/tls/tls.crt", "/etc/app/tree"} {
		found := false
		for _, warning := range got {
			if strings.Contains(warning, want) && strings.Contains(warning, "demo/app") {
				found = true
			}
		}
		if !found {
			t.Errorf("no warning names %s: %v", want, got)
		}
	}
}

func TestSecretTargetWarningsAcceptShmOnly(t *testing.T) {
	set := Set{Configurations: []Configuration{{
		Metadata: Metadata{Name: "app", Project: "demo"},
		Spec: ConfigurationSpec{Files: map[string]FileProjection{
			"/dev/shm/app/tls.crt": certificateProjection(),
		}},
	}}}
	if got := set.SecretTargetWarnings(); len(got) != 0 {
		t.Fatalf("shm target warned: %v", got)
	}
}

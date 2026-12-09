package policy

import "testing"

func TestValidSecretFileAllowsShmSubdirsOnly(t *testing.T) {
	valid := []string{
		"/dev/shm/envoy-gateway/resources",
		"/dev/shm/envoy-gateway/resources/01-tls-secret.yaml",
		"/etc/envoy-gateway/resources",
	}
	for _, p := range valid {
		if !ValidSecretFile(p) {
			t.Fatalf("expected %q to be valid", p)
		}
	}
	invalid := []string{
		"/dev",
		"/dev/shm",
		"/dev/null",
		"/dev/shm/../null",
		"/proc/self/environ",
	}
	for _, p := range invalid {
		if ValidSecretFile(p) {
			t.Fatalf("expected %q to be rejected", p)
		}
	}
	if !IsShmSecretRoot("/dev/shm/envoy-gateway/resources") {
		t.Fatal("expected IsShmSecretRoot to match /dev/shm subdir")
	}
	if IsShmSecretRoot("/dev/shm") || IsShmSecretRoot("/etc/envoy-gateway/resources") {
		t.Fatal("unexpected IsShmSecretRoot match")
	}
}

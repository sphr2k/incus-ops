package deploymentstatus

import "testing"

func TestReleaseAndDevVersionsAreValid(t *testing.T) {
	for version, valid := range map[string]bool{
		"v0.41.0":               true,
		"v0.41.0-dev.6f214e6":   true,
		"0.41.0":                false,
		"v0.41.0-dev":           false,
		"v0.41.0-dev.6F214E6":   false,
		"v0.41.0-rc.1":          false,
		"v0.41.0-dev.6f214e6x":  false,
	} {
		if ValidVersion(version) != valid {
			t.Fatalf("ValidVersion(%q) = %v", version, !valid)
		}
	}
}

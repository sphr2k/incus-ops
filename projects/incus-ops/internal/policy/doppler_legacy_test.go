package policy

import "testing"

// A bundle persisted by the release before ADR-044 names the token location
// instead of the provider. The broker and journal must still decode and
// validate it, or the upgrade cannot acknowledge the fenced revision.
func TestDopplerSourceDecodesEarlierTokenLocation(t *testing.T) {
	var source ProviderSource
	raw := []byte(`{"doppler":{"project":"fixture","config":"dev","token":{"volume":"ops-broker-keys","directory":"private"},"tokenKey":"doppler-token"}}`)
	if err := DecodeStrict(raw, &source); err != nil {
		t.Fatalf("earlier bundle shape rejected: %v", err)
	}
	if !source.Valid() {
		t.Fatal("earlier bundle shape is not valid")
	}
}

func TestDopplerSourceNamesOneTokenLocation(t *testing.T) {
	legacy := &LocalSource{Volume: "ops-broker-keys", Directory: "private"}
	for name, source := range map[string]DopplerSource{
		"provider":      {Project: "p", Config: "c", Provider: "doppler"},
		"legacy":        {Project: "p", Config: "c", LegacyToken: legacy, LegacyTokenKey: "doppler-token"},
		"both":          {Project: "p", Config: "c", Provider: "doppler", LegacyToken: legacy, LegacyTokenKey: "doppler-token"},
		"neither":       {Project: "p", Config: "c"},
		"legacy no key": {Project: "p", Config: "c", LegacyToken: legacy},
	} {
		want := name == "provider" || name == "legacy"
		if got := (ProviderSource{Doppler: &source}).Valid(); got != want {
			t.Errorf("%s: Valid() = %v, want %v", name, got, want)
		}
	}
}

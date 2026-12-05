package policy

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRegistryCredentialsCannotBeSelectedByLegacyWorkload(t *testing.T) {
	provider := ProviderSource{Doppler: &DopplerSource{Project: "fixture", Config: "dev",
		Token: LocalSource{Volume: "ops-token", Directory: "private"}, TokenKey: "token"}}
	bundle := Bundle{Version: Version, Epoch: uuid.New(), Generation: 1, Bindings: []Binding{{
		ID: "b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ResourceID: uuid.New(), Project: "fixture", Instance: "workload",
		Provider: Doppler, Env: map[string]string{"APP_PASSWORD": "REGISTRY_PASSWORD"},
	}}, Registries: []RegistryGrant{{
		Target: RegistryTarget{Project: "fixture", Image: "image", Secret: "pull", Registry: "https://registry.example",
			Repository: "team/image", Digest: "sha256:" + strings.Repeat("a", 64)},
		Username: Projection{Source: provider, Key: "REGISTRY_USER"},
		Password: Projection{Source: provider, Key: "REGISTRY_PASSWORD"},
	}}}
	if _, _, err := bundle.Encode(); err == nil {
		t.Fatal("legacy workload mapping selected a registry input")
	}
	bundle.Bindings[0].Env["APP_PASSWORD"] = "WORKLOAD_PASSWORD"
	if _, _, err := bundle.Encode(); err != nil {
		t.Fatalf("unrelated legacy workload key failed: %v", err)
	}
}

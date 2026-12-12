package engine

import (
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/logging"
)

func TestWithLogLevelSetsADeclaredLevelAndKeepsTheKeyWithoutOne(t *testing.T) {
	config := withLogLevel(api.ConfigMap{"limits.cpu": "2"}, "debug")
	if config[logging.EnvConfigKey] != "debug" || config["limits.cpu"] != "2" {
		t.Fatalf("set: %v", config)
	}
	config = withLogLevel(config, "")
	if config[logging.EnvConfigKey] != "debug" || config["limits.cpu"] != "2" {
		t.Fatalf("omitted level changed the key: %v", config)
	}
}

func TestOnlyADeclaredLogLevelIsDrift(t *testing.T) {
	manual := api.ConfigMap{logging.EnvConfigKey: "debug"}
	if logLevelDiffers(manual, "") {
		t.Fatal("omitted level treated a manual key as drift")
	}
	if logLevelDiffers(manual, "debug") || !logLevelDiffers(manual, "warn") || !logLevelDiffers(api.ConfigMap{}, "info") {
		t.Fatal("declared level drift misreported")
	}
}

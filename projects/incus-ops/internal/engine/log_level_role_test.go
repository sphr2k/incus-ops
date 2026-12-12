package engine

import (
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/logging"
)

func TestWithLogLevelSetsAndRemovesTheRoleKey(t *testing.T) {
	config := withLogLevel(api.ConfigMap{"limits.cpu": "2"}, "debug")
	if config[logging.EnvConfigKey] != "debug" || config["limits.cpu"] != "2" {
		t.Fatalf("set: %v", config)
	}
	config = withLogLevel(config, "")
	if _, set := config[logging.EnvConfigKey]; set || config["limits.cpu"] != "2" {
		t.Fatalf("remove: %v", config)
	}
}

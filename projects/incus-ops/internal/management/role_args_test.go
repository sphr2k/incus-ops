package management

import (
	"errors"
	"testing"

	"github.com/lxc/incus/v7/shared/api"

	"github.com/sphr2k/incus-ops/internal/incusapi"
)

func TestRoleArgsAcceptsBootstrapAndRuntimeBinaries(t *testing.T) {
	for _, tc := range []struct {
		name, entry string
		ok          bool
	}{
		{"bootstrap", incusapi.BootstrapBinary + " reconcile run -apply", true},
		{"runtime", incusapi.RuntimeBinary + " reconcile run -apply", true},
		{"wrong mode", incusapi.BootstrapBinary + " broker run", false},
		{"foreign binary", "/bin/false reconcile run", false},
		{"short", incusapi.BootstrapBinary + " reconcile", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argv, err := roleArgs(&api.Instance{InstancePut: api.InstancePut{
				Config: api.ConfigMap{"oci.entrypoint": tc.entry},
			}}, "reconcile")
			if tc.ok {
				if err != nil {
					t.Fatalf("roleArgs: %v", err)
				}
				if len(argv) < 3 || argv[1] != "reconcile" || argv[2] != "run" {
					t.Fatalf("argv = %#v", argv)
				}
				return
			}
			if !errors.Is(err, errUpgrade) {
				t.Fatalf("err = %v, want errUpgrade", err)
			}
		})
	}
}

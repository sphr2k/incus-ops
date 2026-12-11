package engine

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sphr2k/incus-ops/internal/manifest"
)

// TestHostStartOnIncus applies the ADR-037 derived boot settings to native
// instances on the disposable pinned Incus CI server and restarts the daemon.
// Management roles and unbound workloads must start natively. Secret-bound
// workloads must not, because only the reconciler may start them after a
// fresh broker ACK; restartOnCrash: false and Stopped stay down.
func TestHostStartOnIncus(t *testing.T) {
	if os.Getenv("INCUS_HOST_START_FIXTURE") != "1" {
		t.Skip("requires the isolated Incus 7.7 CI fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const oci = `source: {type: image, protocol: oci, server: "https://registry.example", alias: "demo/app@` + digest + `"}`
	manifests := `
apiVersion: incus-ops.io/v1alpha1
kind: Project
metadata: {name: hoststart}
spec:
  incus:
    config:
      features.storage.volumes: "true"
---
apiVersion: incus-ops.io/v1alpha1
kind: StoragePool
metadata: {name: local}
spec:
  incus: {driver: dir}
---
apiVersion: incus-ops.io/v1alpha1
kind: Network
metadata: {name: mgmt-net}
spec:
  type: bridge
  project: default
---
apiVersion: incus-ops.io/v1alpha1
kind: ManagementConfiguration
metadata: {name: incus-ops}
spec:
  volumes: {ops-reconcile-keys: {directory: keys}}
  incus:
    clientCertificate: {valueFrom: {volumeRef: {volume: ops-reconcile-keys, key: incus-client.crt}}}
    clientKey: {valueFrom: {volumeRef: {volume: ops-reconcile-keys, key: incus-client.key}}}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: doppler}
spec:
  type: localFile
  localFile: {volume: ops-broker-tokens, directory: tokens}
---
apiVersion: incus-ops.io/v1alpha1
kind: IncusOps
metadata: {name: incus-ops}
spec:
  reconcilerRef: {name: hs-reconcile}
  brokerRef: {name: hs-broker}
  brokerProviders: [doppler]
---
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata: {name: bound-cfg}
spec:
  env:
    API_KEY: {valueFrom: {secretRef: {provider: doppler, key: API_KEY}}}
`
	for _, role := range []string{"reconcile", "broker"} {
		manifests += `---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: hs-` + role + `}
spec:
  source:
    oci: {registry: "https://ghcr.io", repository: "sphr2k/incus-ops", digest: "` + digest + `"}
  networkRef: {kind: Network, name: mgmt-net}
  storagePool: local
  powerState: Running
  incus:
    type: container
    architecture: x86_64
    config:
      oci.entrypoint: /ko-app/incus-ops ` + role + ` run
`
	}
	manifests += `---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: hs-unbound}
spec:
  incus: {type: container, ` + oci + `}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: hs-no-restart}
spec:
  restartOnCrash: false
  incus: {type: container, ` + oci + `}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: hs-bound}
spec:
  configurationRefs: [{name: bound-cfg}]
  incus: {type: container, ` + oci + `}
---
apiVersion: incus-ops.io/v1alpha2
kind: Instance
metadata: {name: hs-stopped}
spec:
  powerState: Stopped
  incus: {type: container, ` + oci + `}
`
	set, err := manifest.Decode("hoststart", strings.NewReader(manifests))
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		output, err := exec.CommandContext(ctx, "sudo", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture command %v failed: %v\n%s", args, err, output)
		}
		return string(output)
	}
	wantRunning := map[string]bool{"hs-reconcile": true, "hs-broker": true, "hs-unbound": true}
	var names []string
	for _, instance := range set.Instances {
		name := instance.Metadata.Name
		names = append(names, name)
		args := []string{"incus", "init", "images:alpine/3.22", name, "-c", "security.idmap.isolated=true"}
		if instance.Spec.Incus.Config != nil {
			for key, value := range *instance.Spec.Incus.Config {
				if strings.HasPrefix(key, "boot.") {
					args = append(args, "-c", key+"="+value)
				}
			}
		}
		run(args...)
		if instance.Spec.PowerState == "Running" {
			// The converged state before the host stops.
			run("incus", "start", name)
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"hs-bound", "hs-broker", "hs-no-restart", "hs-reconcile", "hs-stopped", "hs-unbound"}) {
		t.Fatalf("unexpected fixture instances %v", names)
	}
	// Simulate a host shutdown and start of the disposable daemon.
	for _, instance := range set.Instances {
		if instance.Spec.PowerState == "Running" {
			run("incus", "stop", instance.Metadata.Name, "--force")
		}
	}
	run("systemctl", "restart", "incus")
	run("incus", "admin", "waitready", "--timeout", "60")
	status := func() map[string]string {
		var list []struct{ Name, Status string }
		if err := json.Unmarshal([]byte(run("incus", "list", "hs-", "--format", "json")), &list); err != nil {
			t.Fatal(err)
		}
		result := make(map[string]string, len(list))
		for _, item := range list {
			result[item.Name] = item.Status
		}
		return result
	}
	var observed map[string]string
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		observed = status()
		ready := true
		for name := range wantRunning {
			ready = ready && observed[name] == "Running"
		}
		if ready {
			break
		}
	}
	for _, name := range names {
		want := "Stopped"
		if wantRunning[name] {
			want = "Running"
		}
		if observed[name] != want {
			t.Errorf("%s after host start = %s, want %s", name, observed[name], want)
		}
	}
	for _, name := range names {
		run("incus", "delete", name, "--force")
	}
}

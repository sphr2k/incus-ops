package manifest

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVictoriaMetricsReferencesRoundTrip(t *testing.T) {
	var inputs []io.Reader
	for _, file := range []string{"storage.yaml", "providers.yaml", "management.yaml", "victoriametrics.yaml", "project.yaml"} {
		data, err := os.ReadFile(filepath.Join("../../examples/monitoring/gitops", file))
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, bytes.NewReader(data))
	}
	set, err := Decode("", inputs...)
	if err != nil || set.Count() != 13 {
		t.Fatalf("VictoriaMetrics example does not validate: %v", err)
	}
	if err := set.ValidateBootstrap(true); err != nil {
		t.Fatal(err)
	}
	snapshot, err := EncodeSnapshot(set)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := DecodeSnapshot(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	again, err := EncodeSnapshot(restored)
	if err != nil || !bytes.Equal(snapshot, again) {
		t.Fatalf("managed storage and configuration did not round-trip: %v", err)
	}
	instance := restored.Instances[0]
	devices := *instance.Spec.Incus.Devices
	if devices["root"]["pool"] != "metrics" || devices["data"]["source"] != "victoriametrics-data" {
		t.Fatalf("unexpected normalized devices: %v", devices)
	}
	grants, err := restored.InstanceGrants()
	if err != nil || len(grants) != 1 {
		t.Fatalf("cannot compile per-instance grant: %v", err)
	}
	id := Identity{Kind: InstanceKind, Project: "monitoring", Name: "victoriametrics"}
	grant := grants[id].Spec
	if len(grant.Env) != 0 || len(grant.Files) != 3 || len(grant.Outputs) != 3 ||
		restored.Project == nil || restored.Management == nil || len(restored.Images) != 1 {
		t.Fatalf("expected three file-only outputs, got %+v", grant)
	}
}

func TestBootstrapRequiresManagedRootsAndGitCredential(t *testing.T) {
	var inputs []io.Reader
	for _, file := range []string{"project.yaml", "storage.yaml", "providers.yaml", "management.yaml"} {
		data, err := os.ReadFile(filepath.Join("../../examples/monitoring/gitops", file))
		if err != nil {
			t.Fatal(err)
		}
		if file == "management.yaml" {
			data = bytes.ReplaceAll(data, []byte("    gitToken: {name: reconcile-inputs, key: git-token}\n"), nil)
		}
		inputs = append(inputs, bytes.NewReader(data))
	}
	set, err := Decode("", inputs...)
	if err != nil {
		t.Fatal(err)
	}
	if err := set.ValidateBootstrap(false); err != nil {
		t.Fatalf("bootstrap should not require application workloads or a credential for public Git: %v", err)
	}
	if set.ValidateBootstrap(true) == nil {
		t.Fatal("authenticated source accepted without a runtime Git credential")
	}
	set.Management = nil
	if set.ValidateBootstrap(false) == nil {
		t.Fatal("bootstrap accepted a snapshot without a ManagementDeployment")
	}
}

func TestManagementRejectsMissingOrReconcilerBrokerProvider(t *testing.T) {
	for _, invalid := range []string{"unknown-provider", "reconcile-files"} {
		t.Run(invalid, func(t *testing.T) {
			var inputs []io.Reader
			for _, file := range []string{"project.yaml", "storage.yaml", "providers.yaml", "management.yaml"} {
				data, err := os.ReadFile(filepath.Join("../../examples/monitoring/gitops", file))
				if err != nil {
					t.Fatal(err)
				}
				if file == "management.yaml" {
					data = bytes.ReplaceAll(data, []byte("brokerProviders: [doppler]"), []byte("brokerProviders: ["+invalid+"]"))
				}
				inputs = append(inputs, bytes.NewReader(data))
			}
			if _, err := Decode("", inputs...); err == nil {
				t.Fatal("management accepted an unavailable or unauthorized broker provider")
			}
		})
	}
}

func TestFileBlockScalarPreservesBytes(t *testing.T) {
	const file = "apiVersion: incus-ops.io/v1alpha1\nkind: File\nmetadata: {name: scrape}\nspec:\n  content: "
	for _, mode := range []struct{ indicator, ending string }{{"|", "\n"}, {"|-", ""}} {
		withBlock, err := Decode("home", strings.NewReader(file+mode.indicator+"\n    a: 1\n    b: 2\n"))
		want := "a: 1\nb: 2" + mode.ending
		if err != nil || *withBlock.Files[0].Spec.Content != want {
			t.Fatalf("wrong decoded bytes for %s: %v", mode.indicator, err)
		}
		data, err := EncodeSnapshot(withBlock)
		if err != nil {
			t.Fatal(err)
		}
		reopened, err := DecodeSnapshot(data)
		if err != nil || *reopened.Files[0].Spec.Content != want {
			t.Fatalf("snapshot changed decoded bytes for %s: %v", mode.indicator, err)
		}
	}
}

func TestSecretConsumptionIsScopedToInstance(t *testing.T) {
	secret := `{
	  apiVersion: "incus-ops.io/v1alpha1", kind: "Secret",
	  metadata: {name: "shared", project: "home"},
	  spec: {provider: "doppler", keys: {public: {key: "PUBLIC_KEY"}, private: "PRIVATE_KEY"}}
	}`
	app := instanceFixture("", `secretEnv: {TICKET: {name: "shared", key: "public"}}`)
	set, err := Decode("home", strings.NewReader(app), strings.NewReader(secret))
	if err != nil {
		t.Fatal(err)
	}
	grants, err := set.InstanceGrants()
	outputs := grants[Identity{Kind: InstanceKind, Project: "home", Name: "demo"}].Spec.Env
	if err != nil || len(outputs) != 1 || outputs[0].Key != "PUBLIC_KEY" {
		t.Fatalf("unexpected grant: %v, %v", outputs, err)
	}
	for name, source := range map[string]string{
		"cross-project": strings.Replace(secret, `project: "home"`, `project: "other"`, 1),
		"registry-only": `{apiVersion: "incus-ops.io/v1alpha1",kind: "Secret",metadata: {name: "shared"},
			spec: {provider: "doppler",type: "RegistryAuth",scope: {registry: "https://ghcr.io",repositories: ["example/app"]},
			keys: {username: "USER",password: "PASSWORD"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			input := app
			if name == "registry-only" {
				input = strings.Replace(input, `key: "public"`, `key: "username"`, 1)
			}
			if _, err := Decode("home", strings.NewReader(input), strings.NewReader(source)); err == nil {
				t.Fatal("workload could reference an unauthorized projection")
			}
		})
	}
}

func TestLocalProviderTokenIsReservedAcrossSecretAliases(t *testing.T) {
	const providers = `apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: local}
spec:
  type: localFile
  localFile: {volume: ops-tokens, directory: private}
---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: doppler}
spec:
  type: doppler
  doppler: {project: sample, config: dry, tokenRef: {name: token, key: credential}}
---
apiVersion: incus-ops.io/v1alpha1
kind: Secret
metadata: {name: token}
spec: {provider: local, keys: {credential: provider-token}}
---
apiVersion: incus-ops.io/v1alpha1
kind: Secret
metadata: {name: shared}
spec: {provider: local, keys: {private: provider-token, public: note}}
`
	allowed := instanceFixture("", `secretEnv: {TICKET: {name: "shared", key: "public"}}`)
	set, err := Decode("home", strings.NewReader(allowed), strings.NewReader(providers))
	if err != nil {
		t.Fatal(err)
	}
	grants, err := set.InstanceGrants()
	outputs := grants[Identity{Kind: InstanceKind, Project: "home", Name: "demo"}].Spec.Outputs
	if err != nil || len(outputs) != 1 {
		t.Fatalf("expected one locally resolved grant: %v", err)
	}
	denied := strings.Replace(allowed, `key: "public"`, `key: "private"`, 1)
	if _, err := Decode("home", strings.NewReader(denied), strings.NewReader(providers)); err == nil {
		t.Fatal("workload selected a protected provider token through an alias")
	}
	sharedToken := providers + `---
apiVersion: incus-ops.io/v1alpha1
kind: SecretProvider
metadata: {name: second-doppler}
spec:
  type: doppler
  doppler: {project: sample, config: second, tokenRef: {name: shared, key: private}}
`
	if _, err := Decode("home", strings.NewReader(allowed), strings.NewReader(sharedToken)); err == nil {
		t.Fatal("multiple management consumers acquired the same protected credential")
	}
}

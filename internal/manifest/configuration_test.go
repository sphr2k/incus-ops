package manifest

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func monitoringManifests(t *testing.T, includeWorkload bool, edit func(string, []byte) []byte) []io.Reader {
	t.Helper()
	files := []string{"storage.yaml", "providers.yaml", "management.yaml", "project.yaml", "network.yaml"}
	if includeWorkload {
		files = append(files, "victoriametrics.yaml")
	}
	var inputs []io.Reader
	for _, file := range files {
		data, err := os.ReadFile(filepath.Join("../../examples/monitoring/gitops", file))
		if err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			data = edit(file, data)
		}
		inputs = append(inputs, bytes.NewReader(data))
	}
	return inputs
}

func TestVictoriaMetricsReferencesRoundTrip(t *testing.T) {
	set, err := Decode("", monitoringManifests(t, true, nil)...)
	if err != nil || set.Count() != 17 {
		t.Fatalf("VictoriaMetrics example does not validate: %v", err)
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
	plan, err := restored.PlanBootstrap(true)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Reconciler.Metadata.Name != "incus-ops-reconcile" || plan.Broker.Metadata.Name != "incus-ops-broker" ||
		plan.Reconciler.Spec.ImageRef == nil || plan.Broker.Spec.ImageRef == nil ||
		*plan.Reconciler.Spec.ImageRef != *plan.Broker.Spec.ImageRef || !slices.Equal(plan.Pools, []string{"metrics"}) {
		t.Fatalf("incorrect management Instance references or required pools")
	}
	var devices map[string]map[string]string
	for _, instance := range restored.Instances {
		if instance.Metadata.Name == "victoriametrics" {
			devices = *instance.Spec.Incus.Devices
		}
	}
	if devices["root"]["pool"] != "metrics" || devices["data"]["source"] != "victoriametrics-data" {
		t.Fatalf("unexpected normalized Victoriametrics devices: %v", devices)
	}
	grants, err := restored.InstanceGrants()
	if err != nil || len(grants) != 1 {
		t.Fatalf("cannot compile per-instance grant: %v", err)
	}
	id := Identity{Kind: InstanceKind, Project: "monitoring", Name: "victoriametrics"}
	grant := grants[id].Spec
	if len(grant.Env) != 0 || len(grant.Files) != 3 || len(grant.Outputs) != 3 ||
		restored.Project == nil || restored.IncusOps == nil || len(restored.Images) != 2 {
		t.Fatalf("expected three file-only outputs, got %+v", grant)
	}
}

func TestBootstrapRequiresManagedRootsAndGitCredential(t *testing.T) {
	const unrelated = `---
apiVersion: incus-ops.io/v1alpha1
kind: StoragePool
metadata: {name: unrelated}
spec: {incus: {driver: dir}}
`
	set, err := Decode("", monitoringManifests(t, false, func(file string, data []byte) []byte {
		switch file {
		case "management.yaml":
			return bytes.ReplaceAll(data, []byte("    gitToken: {name: reconcile-inputs, key: git-token}\n"), nil)
		case "storage.yaml":
			return append(data, unrelated...)
		default:
			return data
		}
	})...)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := set.PlanBootstrap(false)
	if err != nil || !slices.Equal(plan.Pools, []string{"metrics"}) {
		t.Fatalf("bootstrap should require only the management dependencies for public Git: %v", err)
	}
	if _, err := set.PlanBootstrap(true); err == nil {
		t.Fatal("authenticated source accepted without a runtime Git credential")
	}
	for i := range set.Instances {
		if set.Instances[i].Metadata.Name == plan.Broker.Metadata.Name {
			set.Instances[i].Spec.PowerState = "Stopped"
		}
	}
	if _, err := set.PlanBootstrap(false); err == nil {
		t.Fatal("bootstrap accepted a stopped broker")
	}
	set.IncusOps = nil
	if _, err := set.PlanBootstrap(false); err == nil {
		t.Fatal("bootstrap accepted a snapshot without IncusOps")
	}
}

func TestIncusOpsRejectsInvalidRoleAndProviderReferences(t *testing.T) {
	for _, test := range []struct{ name, field, invalid string }{
		{"missing-provider", "brokerProviders: [doppler]", "brokerProviders: [unknown-provider]"},
		{"reconciler-provider", "brokerProviders: [doppler]", "brokerProviders: [reconcile-files]"},
		{"missing-role", "brokerRef: {name: incus-ops-broker}", "brokerRef: {name: missing}"},
		{"same-role", "brokerRef: {name: incus-ops-broker}", "brokerRef: {name: incus-ops-reconcile}"},
		{"foreign-role", "  name: incus-ops-broker\n", "  name: incus-ops-broker\n  project: foreign\n"},
		{"missing-image", "imageRef: {name: incus-ops-release}", "imageRef: {name: unknown-image}"},
		{"missing-pool", "storagePool: metrics", "storagePool: missing"},
		{"broker-dependent-credential", "storagePool: metrics", "storagePool: metrics\n  secretEnv: {TOKEN: {name: victoriametrics-tls, key: metrics.crt}}"},
		{"old-envelope", "kind: IncusOps", "kind: ManagementDeployment"},
	} {
		t.Run(test.name, func(t *testing.T) {
			inputs := monitoringManifests(t, true, func(file string, data []byte) []byte {
				if file == "management.yaml" {
					if !bytes.Contains(data, []byte(test.field)) {
						t.Fatalf("fixture is missing field %q", test.field)
					}
					return bytes.Replace(data, []byte(test.field), []byte(test.invalid), 1)
				}
				return data
			})
			if _, err := Decode("", inputs...); err == nil {
				t.Fatal("bootstrap accepted an invalid declaration")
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

func TestDopplerProviderMaxAgeCompilesIntoWorkloadGrant(t *testing.T) {
	const input = `apiVersion: incus-ops.io/v1alpha1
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
  maxAge: 60s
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
spec: {provider: doppler, keys: {public: PUBLIC, private: PRIVATE}}
`
	app := instanceFixture("", `secretEnv: {TICKET: {name: "shared", key: "public"}}`)
	set, err := Decode("home", strings.NewReader(app), strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	grants, err := set.InstanceGrants()
	if err != nil {
		t.Fatal(err)
	}
	outputs := grants[Identity{Kind: InstanceKind, Project: "home", Name: "demo"}].Spec.Outputs
	if len(outputs) != 1 {
		t.Fatal("cache opt-in expanded the workload grant")
	}
	for _, projection := range outputs {
		if projection.Key != "PUBLIC" || projection.Source.Doppler.MaxAge != time.Minute {
			t.Fatal("unexpected projection or missing provider freshness policy")
		}
	}
	for _, invalid := range []string{
		strings.Replace(input, "maxAge: 60s", "maxAge: 0s", 1),
		strings.Replace(input, "maxAge: 60s", "maxAge: -1s", 1),
		strings.Replace(input, "maxAge: 60s", "maxAge: forever", 1),
		strings.Replace(input, "type: localFile", "type: localFile\n  maxAge: 60s", 1),
	} {
		if _, err := Decode("home", strings.NewReader(app), strings.NewReader(invalid)); err == nil {
			t.Fatal("invalid provider maxAge accepted")
		}
	}
}

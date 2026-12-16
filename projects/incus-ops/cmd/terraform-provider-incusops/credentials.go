package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"

	"github.com/sphr2k/incus-ops/internal/bootstrap"
)

// credentialsVolume is the fixed name of the reconciler's credentials volume
// (ADR-044). It only appears in messages and the resource ID.
const credentialsVolume = "ops-credentials"

// pathFields are the settings whose files are read at plan time.
var pathFields = []string{"incus_client_certificate_file", "incus_client_key_file", "git_token_file", "provider_token_files"}

func credentialsResource() *schema.Resource {
	return &schema.Resource{
		Schema: map[string]*schema.Schema{
			"endpoint":                      {Type: schema.TypeString, Required: true},
			"project":                       {Type: schema.TypeString, Required: true, ForceNew: true},
			"cluster_member":                {Type: schema.TypeString, Optional: true, ForceNew: true},
			"incus_client_certificate_file": {Type: schema.TypeString, Required: true},
			"incus_client_key_file":         {Type: schema.TypeString, Required: true},
			"git_token_file":                {Type: schema.TypeString, Optional: true},
			"provider_token_files": {
				Type: schema.TypeMap, Optional: true, Elem: &schema.Schema{Type: schema.TypeString},
			},
			// digests maps each volume file to the SHA-256 of its content. The
			// state never holds file contents.
			"digests": {
				Type: schema.TypeMap, Computed: true, Elem: &schema.Schema{Type: schema.TypeString},
			},
		},
		CustomizeDiff: planCredentials,
		CreateContext: createCredentials,
		ReadContext:   readCredentials,
		UpdateContext: updateCredentials,
		DeleteContext: deleteCredentials,
	}
}

func credentialSpec(data values) bootstrap.CredentialSpec {
	spec := bootstrap.CredentialSpec{
		ClientCert: data.Get("incus_client_certificate_file").(string),
		ClientKey:  data.Get("incus_client_key_file").(string),
		GitToken:   data.Get("git_token_file").(string),
		Providers:  map[string]string{},
	}
	for name, file := range data.Get("provider_token_files").(map[string]any) {
		spec.Providers[name] = file.(string)
	}
	return spec
}

// credentialConnection reaches Incus as the operator, through the same
// INCUS_OPS_*_FILE variables that incusops_bootstrap uses.
func credentialConnection(data values) (bootstrap.CredentialConnection, error) {
	paths := map[string]string{}
	for _, variable := range []string{"INCUS_OPS_SERVER_CERT_FILE", "INCUS_OPS_CLIENT_CERT_FILE", "INCUS_OPS_CLIENT_KEY_FILE"} {
		paths[variable] = os.Getenv(variable)
		if !filepath.IsAbs(paths[variable]) {
			return bootstrap.CredentialConnection{}, fmt.Errorf("%s must be an absolute file path", variable)
		}
	}
	return bootstrap.CredentialConnection{
		Endpoint:      data.Get("endpoint").(string),
		Project:       data.Get("project").(string),
		ClusterMember: data.Get("cluster_member").(string),
		ServerCert:    paths["INCUS_OPS_SERVER_CERT_FILE"],
		OperatorCert:  paths["INCUS_OPS_CLIENT_CERT_FILE"],
		OperatorKey:   paths["INCUS_OPS_CLIENT_KEY_FILE"],
	}, nil
}

func clearFiles(files []bootstrap.CredentialFile) {
	for _, file := range files {
		clear(file.Data)
	}
}

// planCredentials reads the local files and sets the new digests, so that a
// changed file shows as a difference in the plan.
func planCredentials(_ context.Context, diff *schema.ResourceDiff, _ any) error {
	for _, field := range pathFields {
		if !diff.NewValueKnown(field) {
			return diff.SetNewComputed("digests")
		}
	}
	files, err := credentialSpec(diff).Files()
	if err != nil {
		return err
	}
	defer clearFiles(files)
	return diff.SetNew("digests", bootstrap.CredentialDigests(files))
}

func createCredentials(ctx context.Context, data *schema.ResourceData, _ any) diag.Diagnostics {
	return writeCredentials(ctx, data, nil)
}

func updateCredentials(ctx context.Context, data *schema.ResourceData, _ any) diag.Diagnostics {
	oldDigests, _ := data.GetChange("digests")
	previous := slices.Collect(maps.Keys(toDigests(oldDigests)))
	return writeCredentials(ctx, data, previous)
}

func toDigests(value any) map[string]any {
	digests, _ := value.(map[string]any)
	return digests
}

// writeCredentials makes the volume hold the desired files. previous names the
// files managed before this change.
func writeCredentials(ctx context.Context, data *schema.ResourceData, previous []string) diag.Diagnostics {
	files, err := credentialSpec(data).Files()
	if err != nil {
		return diag.FromErr(err)
	}
	defer clearFiles(files)
	conn, err := credentialConnection(data)
	if err != nil {
		return diag.FromErr(err)
	}
	creds, err := bootstrap.OpenCredentials(ctx, conn)
	if err != nil {
		return diag.FromErr(err)
	}
	defer creds.Close()
	if err := creds.Sync(ctx, files, previous); err != nil {
		return diag.FromErr(err)
	}
	data.SetId(data.Get("project").(string) + "/" + credentialsVolume)
	return diag.FromErr(data.Set("digests", bootstrap.CredentialDigests(files)))
}

// readCredentials refreshes the digests of the files in state. A missing file
// drops out, so that drift shows in the plan.
func readCredentials(ctx context.Context, data *schema.ResourceData, _ any) diag.Diagnostics {
	conn, err := credentialConnection(data)
	if err != nil {
		return diag.FromErr(err)
	}
	creds, err := bootstrap.OpenCredentials(ctx, conn)
	if err != nil {
		return diag.FromErr(err)
	}
	defer creds.Close()
	names := slices.Collect(maps.Keys(toDigests(data.Get("digests"))))
	digests, err := creds.Digests(ctx, names)
	if err != nil {
		return diag.FromErr(err)
	}
	return diag.FromErr(data.Set("digests", digests))
}

// deleteCredentials only forgets the resource. Like incusops_bootstrap, it
// never touches the Incus resources, and the files stay in the volume.
func deleteCredentials(_ context.Context, _ *schema.ResourceData, _ any) diag.Diagnostics {
	return diag.Diagnostics{{
		Severity: diag.Warning,
		Summary:  "incusops_credentials removed from state only",
		Detail: "The files in the " + credentialsVolume + " volume were not deleted and the reconciler keeps using them. " +
			"Remove or rotate them with incusops_credentials or by re-running incusops_bootstrap.",
	}}
}

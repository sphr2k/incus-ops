package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/plugin"

	"github.com/sphr2k/incus-ops/internal/bootstrap"
	"github.com/sphr2k/incus-ops/internal/gitsource"
)

const providerAddress = "incusops.local/sphr2k/incusops"

var r2Host = regexp.MustCompile(`^[a-f0-9]{32}\.r2\.cloudflarestorage\.com$`)

type values interface {
	Get(string) any
}

func main() {
	plugin.Serve(&plugin.ServeOpts{
		ProviderAddr: providerAddress,
		ProviderFunc: provider,
	})
}

func provider() *schema.Provider {
	fields := map[string]*schema.Schema{
		"git_url": {}, "git_ref": {}, "manifest_path": {}, "revision": {},
		"endpoint": {}, "project": {}, "r2_endpoint": {}, "bucket": {}, "checkpoint_key": {},
	}
	for _, field := range fields {
		field.Type = schema.TypeString
		field.Required = true
		field.ForceNew = true
	}
	fields["cluster_member"] = &schema.Schema{Type: schema.TypeString, Optional: true, ForceNew: true}
	fields["review_digest"] = &schema.Schema{Type: schema.TypeString, Computed: true}
	fields["review_actions"] = &schema.Schema{
		Type: schema.TypeList, Computed: true, Elem: &schema.Schema{Type: schema.TypeString},
	}

	return &schema.Provider{ResourcesMap: map[string]*schema.Resource{
		"incusops_bootstrap": {
			Schema:        fields,
			CustomizeDiff: plan,
			CreateContext: create,
			ReadContext:   read,
			DeleteContext: func(context.Context, *schema.ResourceData, any) diag.Diagnostics {
				return diag.Errorf("bootstrap has no destroy operation; remove it from OpenTofu state without destroying the Incus resources")
			},
		},
		"incusops_credentials": credentialsResource(),
	}}
}

func options(ctx context.Context, data values) (bootstrap.Options, error) {
	value := func(key string) string { return data.Get(key).(string) }
	r2, err := url.Parse(value("r2_endpoint"))
	if err != nil || r2.Scheme != "https" || !r2Host.MatchString(r2.Host) ||
		r2.User != nil || r2.Path != "" || r2.RawQuery != "" || r2.Fragment != "" {
		return bootstrap.Options{}, errors.New("r2_endpoint must be a Cloudflare R2 HTTPS origin")
	}
	key := value("checkpoint_key")
	if key == "" || strings.HasSuffix(key, "/") || !strings.HasSuffix(key, ".bootstrap.json") {
		return bootstrap.Options{}, errors.New("checkpoint_key must identify a dedicated .bootstrap.json object")
	}
	cloud, err := config.LoadDefaultConfig(ctx, config.WithRegion("auto"))
	if err != nil {
		return bootstrap.Options{}, errors.New("could not load R2 credentials")
	}
	baseEndpoint := r2.String()
	client := s3.NewFromConfig(cloud, func(opts *s3.Options) {
		opts.BaseEndpoint = &baseEndpoint
		opts.UsePathStyle = true
	})
	paths := map[string]string{}
	for _, variable := range []string{
		"INCUS_OPS_GIT_TOKEN_FILE", "INCUS_OPS_SERVER_CERT_FILE",
		"INCUS_OPS_CLIENT_CERT_FILE", "INCUS_OPS_CLIENT_KEY_FILE", "INCUS_OPS_DOPPLER_TOKEN_FILE",
	} {
		paths[variable] = os.Getenv(variable)
		if !filepath.IsAbs(paths[variable]) {
			return bootstrap.Options{}, fmt.Errorf("%s must be an absolute file path", variable)
		}
	}
	return bootstrap.Options{
		Git: gitsource.Config{URL: value("git_url"), Ref: value("git_ref"), Path: value("manifest_path"),
			TokenFile: paths["INCUS_OPS_GIT_TOKEN_FILE"]},
		Revision: value("revision"), Endpoint: value("endpoint"), ClusterMember: value("cluster_member"), ServerCert: paths["INCUS_OPS_SERVER_CERT_FILE"],
		ClientCert: paths["INCUS_OPS_CLIENT_CERT_FILE"], ClientKey: paths["INCUS_OPS_CLIENT_KEY_FILE"],
		BrokerTokens: map[string]string{"doppler": paths["INCUS_OPS_DOPPLER_TOKEN_FILE"]},
		Checkpoints:  &checkpointStore{client: client, bucket: value("bucket"), key: key},
	}, nil
}

func run(ctx context.Context, settings bootstrap.Options, project string) error {
	if err := settings.Validate(); err != nil {
		return err
	}
	source, err := gitsource.New(ctx, settings.Git)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	snapshot, err := source.Poll(ctx)
	if err != nil {
		return err
	}
	set, err := snapshot.Snapshot.Manifests()
	if err != nil {
		return err
	}
	layout, err := set.PlanBootstrap()
	if err != nil {
		return err
	}
	if set.ProjectName() != project {
		return errors.New("the reviewed Git manifest project does not match the provider configuration")
	}
	return bootstrap.Apply(ctx, settings, source, snapshot, set, layout)
}

func plan(ctx context.Context, diff *schema.ResourceDiff, _ any) error {
	if diff.Id() != "" {
		return nil
	}
	settings, err := options(ctx, diff)
	if err != nil {
		return err
	}
	project := diff.Get("project").(string)
	done, err := bootstrap.HandoffStatus(ctx, settings, project, settings.Revision)
	if err != nil {
		return err
	}
	if done {
		if err := diff.SetNew("review_actions", []string{"Existing Incus handoff verified"}); err != nil {
			return err
		}
		return diff.SetNew("review_digest", "handed-off")
	}
	settings.Preview = func(plan bootstrap.LivePlan) error {
		actions, blockers := reviewActions(plan)
		if len(blockers) != 0 {
			return fmt.Errorf("the Incus bootstrap plan has blockers: %s", strings.Join(blockers, "; "))
		}
		if err := diff.SetNew("review_actions", actions); err != nil {
			return err
		}
		return diff.SetNew("review_digest", plan.Digest)
	}
	return run(ctx, settings, project)
}

func create(ctx context.Context, data *schema.ResourceData, _ any) diag.Diagnostics {
	settings, err := options(ctx, data)
	if err != nil {
		return diag.FromErr(err)
	}
	project := data.Get("project").(string)
	done, err := bootstrap.HandoffStatus(ctx, settings, project, settings.Revision)
	if err != nil {
		return diag.FromErr(err)
	}
	if !done {
		settings.ReviewedPlan = data.Get("review_digest").(string)
		if settings.ReviewedPlan == "" || settings.ReviewedPlan == "handed-off" {
			return diag.Errorf("create requires a reviewed bootstrap plan")
		}
		if err := run(ctx, settings, project); err != nil {
			return diag.FromErr(err)
		}
	}
	data.SetId(settings.Revision)
	return nil
}

func read(ctx context.Context, data *schema.ResourceData, _ any) diag.Diagnostics {
	settings, err := options(ctx, data)
	if err != nil {
		return diag.FromErr(err)
	}
	done, err := bootstrap.HandoffStatus(ctx, settings, data.Get("project").(string), settings.Revision)
	if err != nil {
		return diag.FromErr(err)
	}
	if !done {
		return diag.Errorf("could not verify the existing bootstrap handoff")
	}
	return nil
}

// reviewActions renders resource and field-level plan output. Removals keep the
// observed value and leave the desired value empty so absent overrides are explicit.
func reviewActions(plan bootstrap.LivePlan) (actions, blockers []string) {
	for _, change := range plan.Resources {
		action := fmt.Sprintf("%s %s %s/%s", change.Action, change.Kind, change.Scope, change.Name)
		actions = append(actions, action)
		for _, field := range change.Fields {
			switch {
			case field.After == "":
				actions = append(actions, fmt.Sprintf("remove %s/%s %s (was %q)", change.Scope, change.Name, field.Field, field.Before))
			case field.Before == "":
				actions = append(actions, fmt.Sprintf("set %s/%s %s %q", change.Scope, change.Name, field.Field, field.After))
			default:
				actions = append(actions, fmt.Sprintf("change %s/%s %s %q → %q", change.Scope, change.Name, field.Field, field.Before, field.After))
			}
		}
		if change.Action == "blocked" {
			blockers = append(blockers, action+": "+change.Blocker)
		}
	}
	return actions, blockers
}

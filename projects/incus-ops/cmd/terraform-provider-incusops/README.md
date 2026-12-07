# OpenTofu bootstrap provider

The provider calls the same Go bootstrap code as the incus-ops CLI. OpenTofu
holds the S3 backend lock for Apply. A separate R2 object holds the bootstrap
checkpoint, including authorization recorded before the writer handoff.

Use one OpenTofu backend state key per target and keep that key stable across
retries. Give the bootstrap checkpoint a separate key ending in
`.bootstrap.json`. Use the same state and checkpoint keys from every runner.
A plan can reserve the bootstrap identity in R2 before Apply. It reads Incus
without granting writer access or creating Incus resources. Conditional
checkpoint writes reject stale updates.

Build the binary into an unpacked local provider mirror from the Go module:

```sh
mirror=/absolute/path/to/provider-mirror
platform="$(go env GOOS)_$(go env GOARCH)"
package="$mirror/incusops.local/sphr2k/incusops/0.1.0/$platform"
mkdir -p "$package"
go build -o "$package/terraform-provider-incusops_v0.1.0" ./cmd/terraform-provider-incusops
```

Select the mirror with a task-specific `TF_CLI_CONFIG_FILE`:

```hcl
provider_installation {
  filesystem_mirror {
    path = "/absolute/path/to/provider-mirror"
  }
}
```

Use [the example](example/main.tf) to create a private target configuration.
Supply the R2 endpoint, bucket and stable state key to `tofu init` through a
backend configuration file. Use the same R2 credentials for the backend and
the provider through `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`.

Set absolute paths to protected credential files in the process environment.
Keep these values outside HCL and OpenTofu state.

- `INCUS_OPS_GIT_TOKEN_FILE`
- `INCUS_OPS_SERVER_CERT_FILE`
- `INCUS_OPS_CLIENT_CERT_FILE`
- `INCUS_OPS_CLIENT_KEY_FILE`
- `INCUS_OPS_DOPPLER_TOKEN_FILE` for the manifest provider named `doppler`

Run `tofu plan -out=bootstrap.plan`, then `tofu apply bootstrap.plan`. The
provider verifies the exact Git revision and recomputes the reviewed digest
before changing Incus. A retry can recover a completed handoff by checking
the role owner, the handoff marker and the broker acknowledgement. The
resource has no destroy operation.

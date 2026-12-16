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
package="$mirror/incusops.local/sphr2k/incusops/0.3.0-rc.2/$platform"
mkdir -p "$package"
go build -o "$package/terraform-provider-incusops_v0.3.0-rc.2" ./cmd/terraform-provider-incusops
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

## Management credentials

`incusops_credentials` writes the reconciler's credentials into the
`ops-credentials` volume after bootstrap has created it (ADR-044). It reads
the files on the runner and stores only their SHA-256 digests in state. A
changed certificate, key or Git token restarts the reconciler. A changed
provider token does not, because the reconciler reads it on every fetch.
Apply never triggers a handoff.

Connection settings are the same as for `incusops_bootstrap`: the operator
uses `INCUS_OPS_SERVER_CERT_FILE`, `INCUS_OPS_CLIENT_CERT_FILE` and
`INCUS_OPS_CLIENT_KEY_FILE`. Destroy only removes the resource from state and
deletes no files from the volume. A `git_token_file` that is removed from the
configuration stays in the volume as well. A provider token file that leaves
`provider_token_files` is deleted from the volume.

## Checkpoint scope

The checkpoint binds the target and Git source through a versioned scope
(`Target.Version` 2). Each component is a separate digest of one normalized
input: the HTTPS origin, the public key of the pinned server certificate,
the project, the Git URL, ref and path, and the cluster member of a
member-scoped deployment. A reissued certificate with the same key, a
re-encoded PEM file or a trailing slash keeps the scope. A mismatch names
the differing components and never prints the inputs.

Provider 0.1.0 wrote an opaque version 1 scope over the raw PEM text. The
provider upgrades such a checkpoint in place when its inputs still match.
A version 1 scope cannot name the differing component. The first plan or
refresh with 0.2.0 or later writes the version 2 scope, which provider 0.1.0 cannot
read. A plan reservation that has not been applied is superseded by the
next plan even when a scope input changed.

A target bootstrapped before its server joined a cluster has no
`cluster_member`, while its reconciler runs member-scoped. Refresh and plan
read the reconciler's cluster member from its instance and verify the
handoff on that member, so the existing resource needs no replacement.

## Rebinding a handed-off checkpoint

When a scope input of a handed-off target changes, such as a new server key
or endpoint, the provider rebinds the checkpoint automatically. It first
verifies over the pinned connection that both management roles carry the
checkpoint owner, that the reconciler runs the configured project, Git
source, controller and cluster member, that the handoff marker matches the
running roles and that the broker acknowledged the handoff. Only then does
it write the current scope with a conditional R2 update. The original
review binding is kept. A checkpoint whose target is not handed off, or
whose live verification fails, keeps its scope and the plan fails with the
differing components.

# ADR-040 — ManagementConfiguration declares the management credentials

**Status:** Accepted. Implementation tracked in [#384](https://github.com/sphr2k/incus-ops/issues/384). Builds on [ADR-032](032-central-material-delivery.md) (the reconciler holds every provider credential since [#461](https://github.com/sphr2k/incus-ops/pull/461)), the protected-credential model from [#438](https://github.com/sphr2k/incus-ops/issues/438) and the authored management identity of [ADR-039](039-authored-management-identity.md).

## Context

The management roles need a fixed set of credentials: the Incus client certificate and key, an optional Git token and the token of each external secret provider the reconciler resolves (Doppler). Today they are declared indirectly:

- `IncusOps.spec.credentials` names `{provider, key}` pairs, and `SecretProvider.spec.doppler.tokenRef` names another such pair.
- Each pair must point at a `localFile` `SecretProvider` whose volume holds the file. Deployments therefore declare management-only providers (`reconcile-files`, `broker-files`) that no workload may read, and admission has to infer from the references which volumes are management volumes.
- The broker/reconciler split of those providers has been obsolete since the credential cutover: every credential volume is mounted only in the reconciler under `/ops-credentials/<volume>`.

The indirection makes the root of trust look like an ordinary secret provider. It needs special cases in admission, in the protected-credential model and in bootstrap, and the manifests do not say which file serves which role input.

## Decision

**A dedicated kind declares the management credentials.** `kind: ManagementConfiguration` (`incus-ops.io/v1alpha1`) exists at most once, in the project of `IncusOps`. It has two parts:

- `spec.volumes` maps each management credential volume (an `ops-` name) to its directory and owner (`directory`, `uid`, `gid`). Each volume is mounted read-only in the reconciler at `/ops-credentials/<volume>` and never in the broker or a workload.
- Named role slots select one file in such a volume with the source grammar of `Configuration`: `incus.clientCertificate`, `incus.clientKey`, `git.token` (optional) and `providers.<SecretProvider name>.token` for every external provider the reconciler resolves. A slot has exactly one `valueFrom.volumeRef: {volume, key}`.

```yaml
apiVersion: "incus-ops.io/v1alpha1"
kind: "ManagementConfiguration"
metadata:
  name: "incus-ops"
spec:
  volumes:
    ops-reconcile-keys:
      directory: "private"
      uid: 65532
      gid: 65532
  incus:
    clientCertificate:
      valueFrom:
        volumeRef:
          volume: "ops-reconcile-keys"
          key: "incus-client.crt"
    clientKey:
      valueFrom:
        volumeRef:
          volume: "ops-reconcile-keys"
          key: "incus-client.key"
  git:
    token:
      valueFrom:
        volumeRef:
          volume: "ops-reconcile-keys"
          key: "git-token"
  providers:
    doppler:
      token:
        valueFrom:
          volumeRef:
            volume: "ops-reconcile-keys"
            key: "doppler-token"
```

The slots are the management input contract: bootstrap writes the operator's input files to exactly these locations, and the reconciler receives them as runtime flags (`-client-cert`, `-client-key`, `-token-file`) and through its credential root. The file layout is unchanged from the `localFile` form, so an existing deployment keeps its volumes, mounts and paths.

**The trust boundary is explicit.**

- Every volume in `spec.volumes` is a protected management volume as a whole. The protected-credential model (`manifest.ProtectedCredentials`) receives these volumes as its only management source; no workload `Configuration`, DNS provider, registry pull credential or `localFile` provider may read from them.
- A slot cannot use `value`, `gitPath`, `secretRef` or `certificateRef`: the root of trust does not come from Git or from a provider it authenticates (no circularity), and it has no `Live` activation.
- `Instance.spec.configurationRefs` select only `Configuration`. Referencing a `ManagementConfiguration` there is a validation error.
- Every Doppler provider needs a `providers.<name>.token` slot in the `ManagementConfiguration` of its project; every slot names a declared Doppler provider. With an `IncusOps` resource, the `ManagementConfiguration` is in its project and is required.

**One breaking release removes the old form.** `IncusOps.spec.credentials` and `SecretProvider.spec.doppler.tokenRef` are removed. Git admission, `incus-ops validate` and `render` reject a revision that uses them, and a revision with `IncusOps` must declare a `ManagementConfiguration`. A `localFile` `SecretProvider` remains a workload secret source only; it may not name a management volume. `IncusOps.spec.brokerProviders` keeps its meaning (the providers the reconciler serves).

**The identity binds the new kind.** Scheme 2 of the management identity (ADR-039) adds the authored `ManagementConfiguration` spec to the management input; scheme 1 adds its decoded spec. For a set without the kind the hashed bytes are unchanged, so identities computed by earlier releases stay valid.

**Persisted state keeps its meaning.** Journal snapshots and handoff plans written by a release before this one contain the old form. This release still decodes them (journal decoding, never Git admission) and compiles them to the same internal model as a `ManagementConfiguration`, so bootstrap, admission, the protected-credential model, the provider-credential volumes of the cutover and the material authority have one code path. The read path is the only remainder of the old form and is bounded to one release window: it covers upgrades from the release before this one, the cross-release check guards it, and [#486](https://github.com/sphr2k/incus-ops/issues/486) removes it in the first release after the next one, once known deployments run a `ManagementConfiguration` revision. Reading persisted state differs from the v0.29.0 failure (ADR-039): the identity is reproduced from the stored authored input, not from a fresh decode.

**Existing deployments migrate in two GitOps commits, without an intermediate release.** The running release cannot decode a `ManagementConfiguration`, and a reconciler only stages a handoff for a revision it decodes (ADR-039). So the migration is split into two Git revisions:

1. **Upgrade.** The first commit only changes the role image digests to this release and keeps the old credential form, which the running release decodes. Validation of this commit uses the previous CLI, because this release's CLI rejects the old form. The running reconciler stages the handoff as for any upgrade; this release's helper executes it from the staged snapshot and the successor activates that revision from the plan. When the successor then reads the same commit from Git, admission rejects the old form (`candidate_invalid`, naming ADR-040): it keeps the activated revision and its workloads running and stages nothing.
2. **Migrate.** The second commit replaces the old fields and the management-only `localFile` providers with a `ManagementConfiguration` that names the same volumes and keys, and raises the CLI pin. Its authored input changes the management identity. The management transition compares both revisions with their credential declarations replaced by the files they compile to; when those match, it accepts the change as a handoff on the same image without settings changes, and the plan records it (`CredentialsMigrated`). The worker stops and starts both roles with their unchanged layout and writes the new identity. A declaration that compiles to different files is no supported handoff and needs a new bootstrap.

Both steps run through GitOps and the existing handoff; no operator step is involved. Merging the second commit before the first handoff completed leaves the running release with an undecodable revision: it keeps running and stages nothing until the first commit's handoff can proceed, so the commits must land in order. A new deployment bootstraps directly with a `ManagementConfiguration`.

The cross-release check covers the path: the previous release stages the old-form fixtures, this build executes them, rejects the unchanged revision and accepts each fixture's migrated counterpart as a credential migration; a fixture that only this build decodes is reported by the previous release as undecodable instead of staged.

## Consequences

- Manifests state which file serves which role input. The management-only `localFile` providers disappear from deployments.
- Admission no longer infers management volumes from references. The volumes of `ManagementConfiguration` are the management volumes.
- **Breaks:** every Git revision with `IncusOps.spec.credentials` or a Doppler `tokenRef`. Between the two migration commits the deployment runs the activated revision and reports `candidate_invalid`; its status is not fresh until the migrated revision is active. Downgrading below this release after the migration needs the manual recovery path, because earlier releases cannot read the `ManagementConfiguration` in the journal.
- ACME CA and account e-mail stay bootstrap flags in this step. A later change can add them as non-secret slots.

## Alternatives

- **Expand, then contract over two releases.** An intermediate release would accept both forms, so the deployment migrates in Git first and the breaking release follows. Rejected: the old form would stay valid Git input for a whole release.
- **An operator-staged handoff with the new CLI, or a bootstrap/recovery run.** A single commit could change images and form together if an operator staged the plan. Rejected: migrations run through GitOps without operator steps.
- **Decode the old form from Git for the revision the handoff staged.** The successor would readmit its staged commit from Git. Rejected: Git admission would keep accepting the old form, only conditioned on handoff state; reading it only from the journal keeps the authored API cut.
- **A `Configuration` with a management flag.** Workload grammar features (`Live`, Git paths, providers, trees) would need exclusions per flag, and a reference from a workload would only fail on a flag check instead of a kind boundary.
- **Keep `localFile` providers and mark them as management.** The root of trust would still be an ordinary provider, and every consumer of providers would keep the special case.

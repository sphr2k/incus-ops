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
- Every Doppler provider needs a `providers.<name>.token` slot and therefore lives in the project of `IncusOps`; every slot names a declared Doppler provider.

**What is removed.** `IncusOps.spec.credentials` and `SecretProvider.spec.doppler.tokenRef` are removed. A `localFile` `SecretProvider` remains a workload secret source only; it may not name a management volume. `IncusOps.spec.brokerProviders` keeps its meaning (the providers the reconciler serves).

**The identity binds the new kind.** Scheme 2 of the management identity (ADR-039) adds the authored `ManagementConfiguration` spec to the management input. For a set without the kind the hashed bytes are unchanged.

**Delivery is expand, then contract.** A reconciler stages a handoff only for a Git revision it can decode (ADR-039), and every release rejects unknown kinds. A single release that both introduces the kind and removes the old fields would therefore leave a running deployment with no revision that both the old and the new release accept. The change ships in two consecutive releases:

1. **Expand (minor release).** The release accepts `ManagementConfiguration`. A set uses either the new kind or the old fields, never both; the old fields are deprecated. Both forms compile to the same internal management credential model, so bootstrap, admission, the protected-credential model, the provider-credential volumes of the cutover and the material authority have one code path.
2. **Migrate.** A deployment running the expand release replaces its old fields and management-only `localFile` providers with a `ManagementConfiguration` that names the same volumes and keys. The changed authored input changes the management identity. The management transition compares both revisions with their credential declarations replaced by the files they compile to; when those match, it accepts the change as a handoff on the same image without settings changes, and the plan records it (`CredentialsMigrated`). The worker stops and starts both roles with their unchanged layout and writes the new identity. A declaration that compiles to different files still requires a new bootstrap.
3. **Contract (breaking release).** The release removes the old fields and the old compilation path. Its predecessor is the expand release, so the promotion path enforces the migration order; a deployment that still uses the old fields is rejected before staging and keeps its running release.

## Consequences

- Manifests state which file serves which role input. The management-only `localFile` providers disappear from deployments.
- Admission no longer infers management volumes from references. The volumes of `ManagementConfiguration` are the management volumes.
- Upgrading across the contract release requires the migration step on the expand release. Deployments on older releases first upgrade to the expand release.
- ACME CA and account e-mail stay bootstrap flags in this step. A later change can add them as non-secret slots.

## Alternatives

- **One breaking release with legacy tolerance only for the staged snapshot.** The successor would understand the revision it was staged for but reject the same commit when it reads Git again, unless a migrated commit already exists. That couples the handoff to Git timing; after the v0.29.0 handoff failure (ADR-039) we do not accept a release that understands its own staged revision only through decode tolerance.
- **A `Configuration` with a management flag.** Workload grammar features (`Live`, Git paths, providers, trees) would need exclusions per flag, and a reference from a workload would only fail on a flag check instead of a kind boundary.
- **Keep `localFile` providers and mark them as management.** The root of trust would still be an ordinary provider, and every consumer of providers would keep the special case.

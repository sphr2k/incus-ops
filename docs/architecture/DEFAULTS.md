# Defaults and native Incus divergences

| Reference | Value |
|---|---|
| Native baseline | Incus [v7.7.0](https://github.com/lxc/incus/tree/v7.7.0) |
| Current lifecycle implementation | [Manifest normalization](../../projects/incus-ops/internal/manifest/validate.go) |
| Proposed lifecycle contract | [ADR-007](../adr/007-instance-lifecycle.md), [#158](https://github.com/sphr2k/incus-ops/issues/158) |
| Activation | [Versioned v1alpha3 lifecycle migration](LIFECYCLE-MIGRATION.md) |
| Scope | Supported public manifest API and controller-owned native projections; not a complete audit of every Incus setting |

## Lifecycle defaults

| Resource / condition | Field | Legacy | v1alpha3 | Override / constraint |
|---|---|---|---|---|
| Ordinary OCI | `powerState` | Unmanaged (v1alpha1), Running (v1alpha2) | Running | Stopped or Unmanaged explicitly |
| Ordinary OCI | `rootLifecycle` | Persistent | Disposable | Persistent explicitly |
| Disposable OCI | `updatePolicy` | Manual | RecreateRoot | Manual explicitly; restart permission required for RecreateRoot |
| Disposable OCI | `deletionPolicy` | Retain | Delete | Retain explicitly; safe prune gates apply |
| Persistent OCI | `updatePolicy` | Manual | Manual | No destructive root replacement |
| Persistent OCI | `deletionPolicy` | Retain | Retain | No automatic native deletion |
| System container / VM | `powerState` | Unmanaged (v1alpha1), Running (v1alpha2) | Unmanaged | Explicit Running or Stopped |
| System container / VM | `rootLifecycle` | Persistent | Persistent | No Disposable |
| System container / VM | `updatePolicy` | Manual | Manual | Guest OS updates separate |
| System container / VM | `deletionPolicy` | Retain | Retain | No automatic native deletion |
| Management roles | Generic root/update/delete | Protected via dedicated role lifecycle | Persistent / Manual / Retain | Dedicated management rollout; never generic prune |
| StorageVolume | `deletionPolicy` | Retain | Delete | Legacy rejects an explicit Delete; v1alpha3 Retain keeps data after the declaration is removed; pruning needs the global switch and no native users |
| Project / StoragePool / Network | — | Owned by OpenTofu | Not applicable | No manifest kind; referenced by native name and verified |

All fields in this table are incus-ops lifecycle concepts, not native Incus defaults. Source classification includes resolved Image references. Explicit compatible values take precedence. Existing resources retain their legacy effective defaults until reviewed migration; a missing legacy field does not authorize deletion.

## Native Incus divergences and mappings

| Native behavior / setting | Incus v7.7.0 | incus-ops behavior | Classification | Reason / source | Status |
|---|---|---|---|---|---|
| Create / start | Native create and start are separate operations; CLI launch combines them | Ordinary OCI defaults to Running after prerequisite checks | Proposed controller default, not native field default | Desired compute inventory; [native launch](https://github.com/lxc/incus/blob/v7.7.0/cmd/incus/launch.go) | Versioned runtime behavior |
| `boot.autostart` | Unset / last-state restores last state | Rejected in manifests. Derived from `powerState` ([ADR-043](../adr/043-resource-lifecycle.md)): management roles and unbound `Running` workloads `"true"`; secret-bound workloads `"false"` (reconciler starts them after a fresh broker ACK); `Stopped` `"false"`; `Unmanaged` takes the explicit `autoStart` option, default `"false"` (rejected on secret-bound instances). Held `"false"` during root replacement and prune | Controller-derived owned field ([ADR-037](../adr/037-power-policy-host-start.md)) | Prevent host-reboot outages without bypassing verified init and broker authorization; [native config](https://github.com/lxc/incus/blob/v7.7.0/internal/instance/config.go), [manifest normalization](../../projects/incus-ops/internal/manifest/validate.go), [bound path](../../projects/incus-ops/internal/reconcile/bound.go) | Implemented on cited paths |
| `boot.autorestart` | Unexpected-exit restart is opt-in via true | Rejected in manifests. Derived from `powerState` ([ADR-043](../adr/043-resource-lifecycle.md)): `"true"` for management roles and unbound `Running` workloads, `"false"` for secret-bound workloads (the reconciler restarts them after a fresh broker ACK), `Unmanaged` takes the explicit `autoRestart` option (rejected on secret-bound instances) | Controller-derived owned field ([ADR-037](../adr/037-power-policy-host-start.md)) | Management roles have no supervising controller; restart must preserve authorization; [native config](https://github.com/lxc/incus/blob/v7.7.0/internal/instance/config.go), [bound path](../../projects/incus-ops/internal/reconcile/bound.go) | Implemented on cited path |
| `security.protection.delete` | false by default | Explicit true must block automatic prune; never silently clear | Native default preserved; controller guard | [native config](https://github.com/lxc/incus/blob/v7.7.0/internal/instance/config.go) | Runtime prune guard |
| Native image / root lifecycle | Imperative image creation and root replacement | Pinned digest with explicit root policy, guarded replacement and retained custom volumes | Controller policy | [ADR-007](../adr/007-instance-lifecycle.md) | Versioned runtime default |
| Native delete | Explicit native API operation | Verified Git removal authorizes delete only for eligible owned disposable OCI | Controller policy | [Reconciliation](RECONCILIATION.md), [#158](https://github.com/sphr2k/incus-ops/issues/158) | Versioned runtime behavior |

Native settings not explicitly overridden remain subject to the supported native mapping, profile inheritance and server defaults. The table covers verified paths, not all management/import/helper paths. This reference includes the listed mappings and their pinned upstream sources.

## GitOps-only defaults

| Setting / behavior | Legacy | v1alpha3 | Constraint |
|---|---|---|---|
| Global prune | false | true for IncusOps v1alpha3 | Explicit false disables automatic prune |
| File removal | Reference-aware staged projection lifecycle | Remove unused generated projection | Reject dangling references; preserve in-use revisions |
| Secret removal | Reference/grant model | Remove unused grants and projections | Revoke safely; never delete provider-owned secret values |
| ScrapeTarget removal | Absent from discovery output | Omit removed targets from file-SD; empty retired consumer volumes | Implemented publisher path; Homelab/runtime acceptance remains under [#153](https://github.com/sphr2k/incus-ops/issues/153) |
| Storage retention | Retain | Retain | Never cascade from instance deletion |
| Management removal | Protected | Protected | Dedicated recovery/decommission path |
| Unowned or ambiguous native resource | No automatic adoption or mutation | Unchanged | Fresh ownership/identity and complete observer coverage required |
| Invalid/unavailable Git source | Last accepted revision retained | Unchanged | Never interpret source error as deletion |

## Migration and verification

| Gate | Required behavior |
|---|---|
| Existing manifests / journal | Legacy effective defaults preserved until reviewed versioned activation |
| Explicit Retain | Remains Retain |
| Prune eligibility | Verified complete current Git snapshot, full applicable observer coverage, ownership, identity, dependency and deletion-protection checks |
| Retained data | Independent volumes never deleted as a side effect of instance removal |
| Default reference maintenance | Validate against normalization and native mapping tests; record pinned upstream source for each actual override |
| Deployment activation | Separate approval and read-only migration plan |
| Implementation / acceptance | [#158](https://github.com/sphr2k/incus-ops/issues/158) |

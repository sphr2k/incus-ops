# Defaults and native Incus divergences

| Reference | Value |
|---|---|
| Native baseline | Incus [v7.7.0](https://github.com/lxc/incus/tree/v7.7.0) |
| Current lifecycle implementation | [Manifest normalization](../../projects/incus-ops/internal/manifest/validate.go) |
| Proposed lifecycle contract | [ADR-007](../adr/007-instance-lifecycle.md), [#158](https://github.com/sphr2k/incus-ops/issues/158) |
| Activation | Explicit versioned migration; not yet implemented |
| Scope | Supported public manifest API and controller-owned native projections; not a complete audit of every Incus setting |

## Lifecycle defaults

| Resource / condition | Field | Current | Target | Override / constraint |
|---|---|---|---|---|
| Ordinary OCI | `powerState` | Unmanaged | Running | Stopped or Unmanaged explicitly |
| Ordinary OCI | `rootLifecycle` | Persistent | Disposable | Persistent explicitly |
| Disposable OCI | `updatePolicy` | Manual | RecreateRoot | Manual explicitly; restart permission required for RecreateRoot |
| Disposable OCI | `deletionPolicy` | Retain | Delete | Retain explicitly; safe prune gates apply |
| Persistent OCI | `updatePolicy` | Manual | Manual | No destructive root replacement |
| Persistent OCI | `deletionPolicy` | Retain | Retain | No automatic native deletion |
| System container / VM | `powerState` | Unmanaged | Unmanaged | Explicit Running or Stopped |
| System container / VM | `rootLifecycle` | Persistent | Persistent | No Disposable |
| System container / VM | `updatePolicy` | Manual | Manual | Guest OS updates separate |
| System container / VM | `deletionPolicy` | Retain | Retain | No automatic native deletion |
| Management roles | Generic root/update/delete | Protected via dedicated role lifecycle | Persistent / Manual / Retain | Dedicated management rollout; never generic prune |
| StorageVolume / StoragePool | `deletionPolicy` | Retain | Retain | No cascading deletion |
| Project / Network | Removal | Protected | Retain | No automatic native deletion |

All fields in this table are incus-ops lifecycle concepts, not native Incus defaults. Source classification includes resolved Image references. Explicit compatible values take precedence. Existing resources retain their legacy effective defaults until reviewed migration; a missing legacy field does not authorize deletion.

## Native Incus divergences and mappings

| Native behavior / setting | Incus v7.7.0 | incus-ops behavior | Classification | Reason / source | Status |
|---|---|---|---|---|---|
| Create / start | Native create and start are separate operations; CLI launch combines them | Ordinary OCI defaults to Running after prerequisite checks | Proposed controller default, not native field default | Desired compute inventory; [native launch](https://github.com/lxc/incus/blob/v7.7.0/cmd/incus/launch.go) | Proposed |
| `boot.autostart` | Unset / last-state restores last state | Secret-bound workload staging forces false | Mandatory safety override on bound path | Prevent bypass of verified init and broker authorization; [native config](https://github.com/lxc/incus/blob/v7.7.0/internal/instance/config.go), [bound path](../../projects/incus-ops/internal/reconcile/bound.go) | Implemented on cited path |
| `boot.autorestart` | Unexpected-exit restart is opt-in via true | Secret-bound workload staging forces false | Mandatory safety override on bound path | Restart must preserve authorization; [native config](https://github.com/lxc/incus/blob/v7.7.0/internal/instance/config.go), [bound path](../../projects/incus-ops/internal/reconcile/bound.go) | Implemented on cited path |
| `security.protection.delete` | false by default | Explicit true must block automatic prune; never silently clear | Native default preserved; controller guard | [native config](https://github.com/lxc/incus/blob/v7.7.0/internal/instance/config.go) | Proposed prune gate |
| Native image / root lifecycle | Imperative image creation and root replacement | Pinned digest with explicit root policy, guarded replacement and retained custom volumes | Controller policy | [ADR-007](../adr/007-instance-lifecycle.md) | Proposed default change |
| Native delete | Explicit native API operation | Verified Git removal authorizes delete only for eligible owned disposable OCI | Controller policy | [Reconciliation](RECONCILIATION.md), [#158](https://github.com/sphr2k/incus-ops/issues/158) | Proposed |

Native settings not explicitly overridden remain subject to the supported native mapping, profile inheritance and server defaults. The table covers verified paths, not all management/import/helper paths. Complete the mapping audit and add regression coverage during #158.

## GitOps-only defaults

| Setting / behavior | Current | Target | Constraint |
|---|---|---|---|
| Global prune | false (documented design); native instance deletion not implemented | true after versioned activation | Explicit false disables automatic prune |
| File removal | Reference-aware staged projection lifecycle | Remove unused generated projection | Reject dangling references; preserve in-use revisions |
| Secret removal | Reference/grant model | Remove unused grants and projections | Revoke safely; never delete provider-owned secret values |
| ScrapeTarget removal | Not implemented | Remove discovery target | Subject to #153 |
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

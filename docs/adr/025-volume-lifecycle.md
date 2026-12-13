# ADR-025 — Volume retention, operation recovery and artifact collection

> Für die Aufbewahrung deklarierter Datenvolumes gilt im Zielmodell [ADR-043](043-resource-lifecycle.md). Die folgende Entscheidung dokumentiert den bisherigen Stand.

**Status:** Accepted.

## Context

Incus exposes one storage inventory for instance root disks, persistent application data, management state and generated configuration files. These volumes have different owners and lifetimes. An empty `used_by` field reports a lack of native references at the time of the read. The current Git snapshot, a staged rollout, a recovery path or an older supported release can still need that volume.

The reconciler already creates read-only file projections keyed by controller identity and content digest. An obsolete pending intent can survive the removal of its resource from Git and Incus, blocking collection of all file projections. Deployment readback can classify a retired entry for the current snapshot, while recovery still needs to record a durable outcome in the journal.

## Decision

Keep the existing single-writer reconciler and journal. Give each volume the lifecycle of the component that owns it.

| Volume class | Lifecycle |
| --- | --- |
| Instance root disk | Follows the owning instance and its effective root and deletion policies. The volume collector leaves root disks to Incus and the instance lifecycle. |
| Declared application data or unknown ownership | Retain. A separate, explicitly authorized operation is required to remove persistent or foreign data. |
| Management state, credentials and shared control data | Protect across runtime upgrades. A version-specific retirement plan can remove obsolete artifacts after checking that supported runtime, upgrade and recovery paths no longer use them. |
| Reconstructable file projection owned by the reconciler | Collect when fresh desired state, runtime references and outstanding operations prove the artifact obsolete. |

The recovery worker settles an old intent for a retired resource after confirming the accepted revision, recorded identity and authoritative native evidence. It checks for relevant operations even when the response carrying an operation ID was lost. An unexpected replacement, changed desired state or incomplete evidence requires a new evaluation. The journal atomically preserves the terminal outcome and releases the pending intent. Read-only status can report the evidence and the remaining work without changing the journal.

The collector protects active and staged content, handoffs, native references, snapshots and any candidate affected by unresolved recovery. It rechecks current revision and ownership immediately before deletion. A maintenance retry derives eligibility from fresh evidence. Collection status and the reason a volume is retained are visible to operators.

## Alternatives

- **Collect every volume with zero references.** A reference count omits pending operations, API consumers and future phases of a rollout.
- **Retain every volume and clean up manually.** Generated artifacts accumulate after ordinary configuration updates. Every cleanup repeats ownership and recovery checks by hand.
- **Put all generated files on a shared volume.** This reduces native object count. It still requires a file lifecycle and changes isolation, mount and publication behavior.

## Consequences

Recovery and collection can progress after a restart without losing operation history or persistent data. Collection remains conservative when the scope or evidence is incomplete. Management upgrades preserve existing state and describe any retirement explicitly. The [legacy file-transport inventory and retirement plan](../runbooks/management-recovery.md#inventory-legacy-file-transport-volumes) records how operators verify the supported release and recovery dependencies. The current file-projection layout can stay in use while obsolete artifacts are collected.

This decision extends [ADR-005](005-state-journal.md) and [ADR-006](006-ownership.md). [ADR-007](007-instance-lifecycle.md) and [#158](https://github.com/sphr2k/incus-ops/issues/158) own instance lifecycle and migration. Implementation and acceptance are tracked in [#180](https://github.com/sphr2k/incus-ops/issues/180).

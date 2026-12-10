# ADR-033 — Finalize absent retired instances

**Status:** Accepted. Refines [ADR-005](005-state-journal.md); implementation and acceptance are tracked in [#387](https://github.com/sphr2k/incus-ops/issues/387).

## Context

The operation journal preserves ownership and recovery evidence. The deployment-status publisher projects this evidence alongside the accepted Git snapshot and native Incus observations. Reporting a retired instance as `Verified` proves absence, not health, and makes a deleted instance look like a current resource.

## Decision

The reconcile queue finalizes an instance after a fresh accepted snapshot no longer declares or depends on it, scoped observation is complete and reports no instance, and an authorized project-wide native read confirms absence. In a cluster, a member-local miss is insufficient. Protected management instances are not eligible. The finalizer never issues a native mutation and does not depend on prune being enabled.

Pending operations must first pass the existing recovery and settlement path. When launch evidence exists, require current broker acknowledgment of revocation before forgetting it. Persistently remove the journal entry only if the active revision and exact entry still match the proof. A failed or inconclusive check leaves evidence intact. Reintroduction must establish ownership anew under the normal reconcile rules.

The publisher remains read-only. Once an entry is finalized, it has neither a declaration nor an operational record to project, so no client-side history filter is required. Declared-but-missing, still-present retained, and unresolved entries are not finalized. This is not a general audit store or a StorageVolume collection policy.

## Alternatives

A CLI-only filter would leave the projection and journal growing, and could hide unresolved work. Dropping entries on Git removal or on an inventory miss alone would discard recovery evidence or confuse restricted visibility with absence. Keeping settled rows indefinitely preserves history at the cost of making operational state misleading.

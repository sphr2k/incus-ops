# ADR-007 — Native Lifecycle mit expliziter Rootdisk-Policy

**Status:** Proposed.

**Entscheidung:** Image-digest in Git, OCI disposable opt-in `RecreateRoot`, sonst `Manual`. VM/LXC persistent und keine Rebuilds aus Git. Rebuild kann Rootdisk löschen und bei Snapshots nicht zulässig sein; preflight + stop + verify + start, kein ungeprüftes delete-create. HAOS-Import und Guest-Updates separat. `powerState` klar getrennt von Readiness.

**Alternativen:** automatischer Rebuild aller Image-Änderungen (Datenverlust); immutable Blue/Green für jeden Dienst (zusätzliche Ressourcen, State/Mount-Konflikte); niemals Image-Updates (für OCI nicht brauchbar).

**Folgen:** geplante Downtime bei single-instance App-Update, keine DB-Schema-Rollback-Garantie. Expliziter restart policy contract, Boot-Autostart darf Init-Injection nicht umgehen. Revisionswechsel und Crash während Rebuild müssen als eigener Zustand behandelt werden.

## Revision — disposable OCI by default (agreed design, pending implementation)

Ordinary OCI applications follow a Kubernetes-like desired compute inventory: Running, Disposable, RecreateRoot and Delete by default after explicit versioned migration. Persistent OCI, system containers, VMs, independent storage and management roles remain protected. The accepted Git revision authorizes safe pruning of eligible owned disposable instances; no per-instance manual deletion approval is required. Explicit Retain and the global prune override remain available. Native deletion protection, complete observer coverage, ownership, dependency validation and recoverable operation intents remain mandatory.

This supersedes the earlier opt-in defaults only after reviewed migration; existing effective defaults and journal entries must not be silently reinterpreted. The structured [defaults and native Incus divergences](../architecture/DEFAULTS.md) reference records current and target semantics. Implementation and acceptance: [#158](https://github.com/sphr2k/incus-ops/issues/158).

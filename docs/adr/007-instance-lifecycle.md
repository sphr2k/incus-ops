# ADR-007 — Native Lifecycle mit expliziter Rootdisk-Policy

**Status:** Proposed.

**Entscheidung:** Image-digest in Git, OCI disposable opt-in `RecreateRoot`, sonst `Manual`. VM/LXC persistent und keine Rebuilds aus Git. Rebuild kann Rootdisk löschen und bei Snapshots nicht zulässig sein; preflight + stop + verify + start, kein ungeprüftes delete-create. HAOS-Import und Guest-Updates separat. `powerState` klar getrennt von Readiness.

**Alternativen:** automatischer Rebuild aller Image-Änderungen (Datenverlust); immutable Blue/Green für jeden Dienst (zusätzliche Ressourcen, State/Mount-Konflikte); niemals Image-Updates (für OCI nicht brauchbar).

**Folgen:** geplante Downtime bei single-instance App-Update, keine DB-Schema-Rollback-Garantie. Expliziter restart policy contract, Boot-Autostart darf Init-Injection nicht umgehen. Revisionswechsel und Crash während Rebuild müssen als eigener Zustand behandelt werden.

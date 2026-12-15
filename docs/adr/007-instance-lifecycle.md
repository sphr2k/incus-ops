# ADR-007 — Native Lifecycle mit expliziter Rootdisk-Policy

> Für die Löschvorgaben für deklarierte Instanzen gilt im Zielmodell [ADR-043](043-resource-lifecycle.md). Die folgende Entscheidung dokumentiert den bisherigen Stand.

**Status:** Proposed.

**Entscheidung:** `incus-ops.io/v1alpha3` aktiviert für gewöhnliche OCI-Instanzen die Defaults Running, Disposable, RecreateRoot und Delete. Persistent OCI, Systemcontainer, VMs und Managementrollen behalten geschützte Root- und Löschrichtlinien. Die bisherigen Versionen behalten ihre effektiven Defaults und Freigabewege. Vor der Migration vergleicht der [Lifecycle-Plan](../architecture/LIFECYCLE-MIGRATION.md) die beiden Git-Stände.

Ein akzeptierter Git-Commit autorisiert den Rebuild eines gepinnten OCI-Images unter RecreateRoot und die Entfernung einer zuvor akzeptierten Delete-Instanz, wenn IncusOps v1alpha3 Prune aktiviert hat. Rebuild prüft die Voraussetzungen, stoppt die Instanz, ersetzt die Rootdisk, bestätigt den Zustand und startet sie wieder. Prune prüft Abhängigkeiten, Löschschutz, Beobachtungsabdeckung und die journalisierte Instanz-UUID. Incus 7.7 adressiert DELETE nach Projekt und Name. Die Prüfung setzt daher ein Single-Writer-Projekt voraus. Unabhängige Volumes bleiben erhalten. HAOS-Import, Guest-Updates und Management-Rollouts haben eigene Freigabewege.

Die [Defaults-Referenz](../architecture/DEFAULTS.md) beschreibt die Abbildung auf Incus und die controllerseitigen Vorgaben. Die Abnahme steht in [#158](https://github.com/sphr2k/incus-ops/issues/158).

**Alternativen:** automatischer Rebuild aller Image-Änderungen (Datenverlust); immutable Blue/Green für jeden Dienst (zusätzliche Ressourcen, State/Mount-Konflikte); niemals Image-Updates (für OCI nicht brauchbar).

**Folgen:** geplante Downtime bei single-instance App-Update, keine DB-Schema-Rollback-Garantie. Expliziter restart policy contract, Boot-Autostart darf Init-Injection nicht umgehen. Revisionswechsel und Crash während Rebuild müssen als eigener Zustand behandelt werden.

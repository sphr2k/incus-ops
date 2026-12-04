# ADR-002 — Eine Go-Codebase, drei Rollen, zwei permanente OCI-Instanzen

**Status:** Accepted-for-design; supersedes den Management-Systemcontainer der früheren architecture.md und secret-broker-plan.md.

**Entscheidung:** `reconcile`, `broker`, `init` als unabhängige Subcommands desselben Release-Binaries. Reconciler und Broker in getrennten nativen OCI-Instanzen. Init als statisches gemountetes Binary vor Original-Entrypoint; kein dauerhaft laufender dritter Prozess. Bootstrap extern via Admin-Client. Kein systemd oder eigener Management-Systemcontainer.

**Alternativen:** Ein Prozess für alle Rollen (einfacher IPC, aber gekoppelte Credentials/Fehlerdomänen); Debian-Systemcontainer (unnötiger Host-in-Host-Betrieb); Pod-/Sidecar-Abstraktion (unnötig).

**Folgen:** Rollenspezifische private Volumes und Berechtigungen; zwei Prozesse mit einem Release-Artefakt, Policy-Vertrag als IPC. Kein harter Schutz gegen vertrauenswürdigen Reconciler mit breiter Incus-Verwaltung. Self-update nicht MVP.

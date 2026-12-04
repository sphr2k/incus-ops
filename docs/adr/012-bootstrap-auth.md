# ADR-012 — Beschränkte API-Identität, manuelles Bootstrap und Updates

**Status:** Proposed.

**Entscheidung:** Bestehende native TLS-Clientzertifikate, project-scoped Reconciler, restricted Project soweit kompatibel; Broker ohne Incus/Git-Zugriff. Bootstrap/Management-Upgrade extern, Managementinstanzen und globale Pools/Projects außerhalb des Source-Scope. Vertrauenswürdiges Git, geschützte Credentials, patched Incus. Kein Self-update MVP.

**Alternativen:** unrestricted global admin API (einfach, zu weit), OpenFGA (zusätzlicher dauerhafter Dienst), eigene PKI/Identity Provider (unnötig), Scriptlet Authorization (interessant, spätere optionale Granularität), selbstverwaltender Reconciler (Bootstrap/Upgrade-Deadlocks und Journal-Migration).

**Folgen:** Manuelle, seltene Management-Operationen. Project-Scope ist keine per-resource Security-Grenze; shared volumes müssen im selben effektiven Projekt liegen. Falls USB/HAOS besondere Devices benötigt, separat administrieren oder Restriction bewusst eng freigeben. Workloads bekommen keinerlei API-Credential.

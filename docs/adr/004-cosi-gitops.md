# ADR-004 — Pull-GitOps mit COSI als eingebetteter Runtime

**Status:** Accepted-for-design.

> [ADR-043](043-resource-lifecycle.md#unabhängige-konvergenz) ersetzt im Zielmodell die pauschale Ablehnung einer Revision bei Manifestfehlern. Eine unlesbare Ressourcenidentität setzt das Pruning im gesamten Verwaltungsbereich aus.

**Entscheidung:** Ein Source, regelmäßig fetch, immutable Commit-Snapshot, all-or-nothing Validierung der Revision; COSI Controllers/QControllers mit einem verpflichtenden, dedizierten `IncusObserverController`: native Incus-Lifecycle-Events über die authentifizierte WebSocket-Verbindung des offiziellen Go Clients, gezielte REST-Reobservation und typisierte Observed Resources in COSI; periodischer vollständiger Resync als Sicherheitsnetz. Keine externe COSI API/Datenbank. Git push erzeugt keinen Webhook und benötigt keine inbound Verbindung. Read-only Plan/Status.

**Alternativen:** simples cron + imperative CLI (keine hinreichende Drift-/Dependency-/Recovery-Semantik); Flux/Argo-Controller portieren (Kubernetes-API-Abhängigkeit, unnötig); Push-CI (ständige Erreichbarkeit/Credentials auf CI-Seite, kein unabhängiges Self-Healing).

**Folgen:** Eventual consistency, keine Transaktion über mehrere Incus-Objekte. Ungültige Revision bleibt inaktiv, gültige kann partiell konvergieren. Kein Pruning bei unvollständiger Coverage. Der IncusObserverController ist eine verbindliche logische Controller-Grenze innerhalb der reconcile-Rolle und alleiniger Writer der Observed Resources und Coverage. Andere Controller-Grenzen bleiben logisch; keine verpflichtende 1:1-Abbildung auf Go-Packages. Event-Payloads sind ausschließlich Invalidierungen, keine Zustandsautorität. Incus REST bleibt authoritative. Bei Verbindungsverlust oder unvollständiger Inventur wird Coverage Unknown und die Mutation im betroffenen Scope bis zum erfolgreichen Resync gesperrt. Kein reines Polling als regulärer Observer und kein separater Daemon. Details: [Observer-Vertrag](../architecture/RECONCILIATION.md#3-incusobservercontroller).

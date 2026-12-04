# ADR-004 — Pull-GitOps mit COSI als eingebetteter Runtime

**Status:** Accepted-for-design.

**Entscheidung:** Ein Source, regelmäßig fetch, immutable Commit-Snapshot, all-or-nothing Validierung der Revision; COSI Controllers/QControllers und native Observer Events + periodischer Resync. Keine externe COSI API/Datenbank. Git push erzeugt keinen Webhook und benötigt keine inbound Verbindung. Read-only Plan/Status.

**Alternativen:** simples cron + imperative CLI (keine hinreichende Drift-/Dependency-/Recovery-Semantik); Flux/Argo-Controller portieren (Kubernetes-API-Abhängigkeit, unnötig); Push-CI (ständige Erreichbarkeit/Credentials auf CI-Seite, kein unabhängiges Self-Healing).

**Folgen:** Eventual consistency, keine Transaktion über mehrere Incus-Objekte. Ungültige Revision bleibt inaktiv, gültige kann partiell konvergieren. Kein Pruning bei unvollständiger Coverage. Controller-Grenzen vorerst logisch, nicht 1:1 verpflichtende Go-Packages.

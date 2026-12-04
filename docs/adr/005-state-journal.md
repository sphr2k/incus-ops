# ADR-005 — Rekonstruierbarer COSI-State, persistentes Side-Effect-Journal

**Status:** Proposed; präzisiert ursprüngliche Minimal-Spec.

**Entscheidung:** COSI in-memory; kleines lokales transaktionales Journal für last-applied Field-Ownership, Resource-IDs, accepted Snapshot, Operation-Intents und Policy-Generation. bbolt als vorgeschlagene Implementierung. Journal enthält keine Secret-Werte. Native Marker helfen Recovery, nicht alleinige Löschgrundlage.

**Alternativen:** rein in-memory und Incus-Marker (weniger Persistenz, aber bei Crash keine zuverlässige Rekonstruktion entfernter Keys/halber Operationen); komplette persistente COSI-Datenbank (mehr persistenter abgeleiteter State, keine Lösung für externe API-Atomizität); separate SQL-Datenbank (unnötig).

**Folgen:** kleines Backup-/Schema-Migrationserfordernis. Journal-Verlust -> kein Apply/Prune ohne Recovery; nie automatische Adoption von Fremdressourcen. Keine externe DB. Persistente Operation-Intents ersetzen nicht ETag und Postcondition-Tests.

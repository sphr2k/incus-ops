# ADR-005 — Rekonstruierbarer COSI-State, persistentes Side-Effect-Journal

> Für die Begründung der Feldhistorie gilt im Zielmodell [ADR-043](043-resource-lifecycle.md). Auch nach einem Neustart ohne Git muss der [zuletzt bekannte Sollzustand](043-resource-lifecycle.md#git-vorübergehend-nicht-erreichbar) verfügbar sein. Für eine [bereits konvergierte Ressource](043-resource-lifecycle.md#konvergenz-nach-einer-unterbrochenen-operation) entfällt der gesonderte Abschlussnachweis. Das lässt offen, ob ein Operationsjournal benötigt wird. Die folgende Entscheidung dokumentiert den bisherigen Stand.

**Status:** Proposed; präzisiert ursprüngliche Minimal-Spec.

**Entscheidung:** COSI in-memory; kleines lokales transaktionales Journal für last-applied Field-Ownership, Resource-IDs, accepted Snapshot, Operation-Intents und Policy-Generation. bbolt als vorgeschlagene Implementierung. Journal enthält keine Secret-Werte. Native Marker helfen Recovery, nicht alleinige Löschgrundlage.

**Alternativen:** rein in-memory und Incus-Marker (weniger Persistenz, aber bei Crash keine zuverlässige Rekonstruktion entfernter Keys/halber Operationen); komplette persistente COSI-Datenbank (mehr persistenter abgeleiteter State, keine Lösung für externe API-Atomizität); separate SQL-Datenbank (unnötig).

**Folgen:** kleines Backup-/Schema-Migrationserfordernis. Journal-Verlust -> kein Apply/Prune ohne Recovery; nie automatische Adoption von Fremdressourcen. Keine externe DB. Persistente Operation-Intents ersetzen nicht ETag und Postcondition-Tests.

Das Journal nutzt den bbolt-Backing-Store von COSI in einem eigenen privaten State. Pro nativer Ressource liegen der ausstehende Intent und die bestätigte Ownership im selben Datensatz. Dadurch können beide in einem COSI-Update gespeichert werden. Eine Prozesssperre schützt den Übergang von der aktiven Git-Revision zur nativen API-Anfrage. Der vor dem API-Aufruf gespeicherte Zustand `Submitting` verlangt nach einem Neustart eine autoritative Prüfung in Incus. Eine nachgewiesene Ablehnung vor der Ausführung gibt den Intent zur Neuplanung frei. Für eine bereits erfasste Operation sind die bestätigte terminale Ablehnung, die passende Operations-ID und ein frischer Read der unveränderten Vorbedingung erforderlich. Das Journal speichert Feldpfade und Digests der kanonischen Werte. Git und ein frischer Incus-GET liefern die Werte für einen neuen Plan.

Der Journal-Header speichert die aktive Revision, die zugehörigen normalisierten Sollressourcen und den Schutz gebundener Instanzen atomar. Der gespeicherte Sollzustand gehört zum privaten Journal-Backup. Die Ressourcendokumente behalten ihre API-Version. Beim Öffnen prüft der Reconciler Schema und Ressourcenanzahl. Ältere Journale werden beim nächsten erfolgreichen Abruf ergänzt. Für einen Rollback auf eine ältere Binary-Version ist das Journal-Backup von vor dem Upgrade erforderlich.

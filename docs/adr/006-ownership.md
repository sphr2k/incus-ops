# ADR-006 — Field Ownership, explizite Adoption und Retain-by-default

**Status:** Proposed.

**Entscheidung:** Managed Config-Keys einzeln, Device-Name atomar, Profiles-Liste atomar. Merge Desired/LastApplied/Live, Preserve unowned fields, fresh GET/ETag, keine SSA-Emulation. Markierte Ressourcen nur mit passendem Journal/Identity; explizite Adoption. MVP Retain-only, Delete opt-in als separater Milestone. Persistente Daten niemals automatisch löschen. Kein Prune bei invalid/offline Git oder fehlender Inventarabdeckung.

**Alternativen:** Full Object Replacement (einfach, löscht manuelle/default Konfiguration); nur create/update ohne Drift (nicht GitOps); prune jedes im Git fehlende Objekt (inakzeptabel).

**Folgen:** Mehr Implementierung als simples API PUT. Konflikte blockieren, Status erklärt Ursachen. Sichere Teardown-/Revocation-Reihenfolge bei Bindings. Keine unkontrollierte Rootdisk- oder Pool-Löschung.

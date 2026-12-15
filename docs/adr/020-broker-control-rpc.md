# ADR-020 — Typisierte Broker-Control-Plane über Unix Domain Sockets

> [ADR-032](032-central-material-delivery.md) supersedes the shared management Unix transport in the target design. Existing deployments use this ADR until the coordinated migration. Workload Unix sockets remain local.

**Status:** Accepted. Implementiert in [PR #99](https://github.com/sphr2k/incus-ops/pull/99). Bootstrap, Betrieb und Management-Upgrades verwenden ausschließlich RPC. Der Dateitransport wurde aus der Laufzeit entfernt. Der explizite einmalige Import aus dem Dateimodus bleibt für bestehende Installationen verfügbar.

**Bezug:** [Issue #97](https://github.com/sphr2k/incus-ops/issues/97); ersetzt den dateibasierten IPC-Transport aus ADR-010. Die Sicherheits- und Recovery-Invarianten aus ADR-010 und die Entscheidungen ADR-004, ADR-008, ADR-009 und ADR-011 gelten weiter.

## Kontext

Reconciler und Broker sind getrennte, vertrauenswürdige OCI-Management-Rollen auf demselben Incus-Host. Vor der Umstellung transportierten zwei Shared Volumes vollständige Policy-Bundles, ACK/Heartbeat, Refresh-Reports und Startup-Intents über atomar geschriebene JSON-Dateien. Das erforderte ein eigenes dateibasiertes Protokoll mit Polling, Dateisperren, Freshness-Prüfung und Fehler-/Recovery-Semantik. COSI und bbolt existieren bereits im Projekt. Die Transportmechanik soll nicht neben dem Controller-Modell zu einem weiteren Framework wachsen.

Fabrik in homelab-platform-components dient als architektonisches Vorbild: fachlich begrenztes RPC über einen lokalen Socket statt einer generischen Remote-State-API. Die konkrete Fabrik-Implementierung und ihre anwendbaren Bibliotheken/Tests sind vor Übernahme anhand der Quelle zu prüfen.

## Entscheidung

Ein dediziertes Management-Socket-Volume (Arbeitsname `ops-broker-control`) ersetzt die beiden Shared-Control-Volumes. Broker bindet den Listener im eigenen RW-Mount; Reconciler verbindet sich über einen RO-Mount desselben Verzeichnisses. Keine TCP-Adresse, TLS-Konfiguration, externe Datenbank oder zusätzliche Runtime-Rolle. Protobuf mit ConnectRPC über AF_UNIX ist die bevorzugte Transportimplementierung; kein handgeschriebenes REST- oder Stream-Framing-Protokoll. HTTP als internes RPC-Framing ist kein Netzwerkdienst. Client und Server nutzen denselben versionierten, deterministisch generierten Wire Contract.

COSI bleibt ein internes Ressourcen-/Controller-Modell. Der Reconciler bildet den beobachteten Broker-Status als typisierte Observed Resources ab; der Broker kann seine lokalen Controller und Zustände analog modellieren, wo dies vorhandene Logik vereinfacht. Keine generische COSI-CRUD-API über die Trust-Grenze, kein geteilter bbolt-Datenbankzugriff, keine Pflicht zu einem zweiten persistierenden State-Framework neben dem bestehenden Journal und Broker-State.

### Fachlicher Vertrag

Folgende Operationen sind semantischer Zielvertrag, keine Festlegung der endgültigen Protobuf-Namen oder Granularität:

| Operation | Verantwortung |
| --- | --- |
| ApplyPolicy | Vollständigen nicht geheimen Snapshot mit Epoch, Generation und kanonischem Hash annehmen; idempotentes, dauerhaftes Acceptance Receipt zurückgeben. |
| GetStatus | Konsistenten Snapshot mit akzeptierter und aktiver Revision, Session, Listener-Readiness und Refresh-Status lesen. |
| WatchStatus | Initialen vollständigen Snapshot und anschließende Statusänderungen liefern; bei Reconnect erneut vollständigen Zustand liefern. |
| ClaimRefresh | Frisches, zur Session/Revision/Binding/Startup passendes Change-Event idempotent für einen Restart-Intent beanspruchen. |
| PrepareStartup | Startup-Intent für den konkreten Binding-Lifecycle armieren; optional mit beanspruchtem Refresh-Event, ohne Secret-Werte zu übertragen. |

Die RPCs sind keine Imperative zum Start/Stop von Incus-Instanzen. Der Reconciler bleibt alleiniger Owner aller Incus-Mutationen und Restart-Entscheidungen; der Broker ist alleiniger Owner von Listenern, Provider-Auflösung und Refresh-Kandidaten. Workload-Init verwendet unverändert seinen bisherigen isolierten Secret-Socket einschließlich Startup-Bestätigung. Kein Provider-Token, Secret-Wert, Secret-Digest oder gerenderter Refresh-Kandidat im Management-RPC, COSI, Journal oder Logs.

### Policy, Readiness und Recovery

Der Reconciler persistiert den beabsichtigten Snapshot samt Revision vor Übermittlung. Der Broker validiert den gesamten Snapshot, lehnt falsche Epoch, kleinere Generation, widersprüchlichen Hash sowie geänderte oder wiederverwendete Binding-IDs ab. Gleiches Bundle ist idempotent; Wiederholung nach verlorener Response liefert dieselbe logische Acceptance. Widerrufene Listener und offene Requests werden vor Freigabe neuer Grants gesperrt; High-Water und Retired-IDs werden dauerhaft gesichert, bevor neue Grants dienen. Der Broker speichert den letzten vollständig angenommenen nicht geheimen Snapshot privat, konsistent mit seinem High-Water-State. Kein Reset auf leere oder ältere Policy bei korruptem State. Expliziter Bootstrap/Restore bleibt Voraussetzung für Epoch-Wechsel. Bei fehlgeschlagener Listener-Umsetzung keine positive Readiness für nicht bereite Bindings; Acceptance ist kein Beweis der Umsetzung oder der Provider-Erreichbarkeit.

Broker-Restart rekonstruiert Listener aus gültigem privatem Snapshot unter neuer Session; Status wird erst nach tatsächlicher Bereitschaft veröffentlicht. Reconciler-Restart synchronisiert denselben journalisierten Desired State erneut. Verbindungsverlust markiert die beobachtete Readiness unbekannt; neue secret-bound Power-Mutationen erfordern frischen Live-Status der erwarteten Revision und Binding-ID. Status-Watches sind Invalidierung/Trigger, kein verlustfreies Event-Log; Snapshot und aktuelle Session sind maßgeblich. Bounded reconnect/backoff, Deadlines, begrenzte Nachrichten und Watch-Queues; langsame Clients dürfen den Broker nicht blockieren. Offline Git bzw. offline Reconciler allein widerruft nicht die zuletzt gültige Policy, wie bisher; noch nicht übermittelte Revocations bleiben unbekannt. Kein implizites neues Lease-Modell.

### Refresh und Startup

Der Broker hält gerenderte Kandidaten und Vergleichsdigests ausschließlich im RAM, unter denselben Gültigkeitsfenstern wie bisher. Change-Status ist an Revision, Session, Binding, bestätigten Startup und opaque Event-ID gebunden. Der Reconciler prüft Ownership, aktuelle Revision, Freshness, `--allow-power` und `allowRestart`, persistiert einen eindeutigen Claim-/Restart-Intent im Journal und beansprucht das Event beim Broker idempotent vor jeder daraus abgeleiteten Power-Mutation. Verlorene Claim-Responses werden mit identischer Intent-ID aufgelöst; keine erneute Autorisierung durch bloßen Replay. Ein beanspruchter frischer Kandidat kann für den zugehörigen armierten Startup wiederverwendet werden. Startup-Bestätigung bleibt Voraussetzung für die nächste Baseline. Session-Wechsel, abgelaufene oder fehlende Kandidaten und widersprüchliche Intents blockieren die betreffende Refresh-Aktion bzw. verlangen frische Reobservation, nicht blindes Restart-Replay. Native Operation Recovery bleibt Aufgabe des bestehenden Journals; keine Exactly-once-Garantie für Incus. Ein persistenter Claim enthält nur nicht geheime Identifikatoren. Der Implementation Contract muss Crash-Fenster und die konservative Behandlung ungewisser Operationen explizit abdecken.

### Trust und Betrieb

Der Management-Socket liegt nicht im Workload-Socket-Volume und wird keiner Workload verfügbar gemacht. Exklusive Verzeichnis-/Socket-Ownership und Incus-Mount-Capability sind die primäre Grenze. Peer-Credentials sind zusätzliche Kontrolle, nur bei nachgewiesener UID/GID-/User-Namespace-Semantik; kein Vertrauen in client-supplied identity oder Container-IP. Sichere stale-socket-Recovery, Single-Writer-Lock, bounded RPCs, keine Reflection-/Debug-Endpunkte und keine sensiblen Payload-Logs. IncusOS bleibt unverändert. Workload-Mounts, Wrapper, Provider, private Credentials und Secret-Delivery werden nicht refaktoriert.

Migration übernimmt die vorhandene Epoch, Generation, Hash, aktive und widerrufene IDs und den letzten gültigen Policy-Snapshot unter gestoppten/koordinierten Management-Rollen. Keine konkurrierenden Policy-Writer und kein stiller Fallback zur alten IPC-Version. Vor Aktivierung ist die konsistente Übernahme des Security-State nachzuweisen. Unbestätigte Refresh-Intents werden nicht als neue Session übernommen; laufende/journalisierte Incus-Operationen werden separat recovered. Rollback darf keine inzwischen widerrufene Capability wieder freigeben. Alte Control-Volumes erst nach verifizierter Migration und separater Freigabe entfernen; private Deployment-Cutover außerhalb dieses öffentlichen Repos.

## Alternativen

- Shared JSON behalten: minimale Transportabhängigkeiten und bestehender persistenter Handoff, aber weiterhin eigene Polling-/ACK-/Intent-Mechanik.
- Generic COSI gRPC State API über UDS: bestehendes State-Interface und Watches, aber größere Autorisierungsfläche und Kopplung an interne Ressourcen; kein fachlicher Acceptance-/Claim-Vertrag.
- Handgeschriebenes JSON/HTTP oder Raw-UDS-Framing: wenige Bibliotheken, aber eigenes Wire-Protokoll und Streaming-/Versionslogik.
- Zentraler State-Service oder Message Broker: zusätzliche Betriebs- und Fehlerdomäne ohne Bedarf.

## Folgen

Ein enger, typisierter Management-Vertrag ersetzt den Dateiaustausch und lässt sich unabhängig von internen COSI-Ressourcen testen und evolvieren. Persistenz und Sicherheitssemantik verschwinden nicht; sie werden von Transport und Live-Readiness getrennt. Zusätzliche RPC-/Codegen-Abhängigkeiten müssen gegen den tatsächlichen Fabrik-Code und vorhandenes Tooling geprüft werden. Keine pauschale Übernahme von Fabrik-Komplexität. Die konkrete Umsetzung, Kompatibilitätsnachweise, Migration und Acceptance werden ausschließlich in Issue #97 verfolgt. Die Incus-Kompatibilitätsprüfung baut den historischen Dateibroker aus einer gepinnten Revision und prüft den Import sowie die Ablehnung eines Downgrades.

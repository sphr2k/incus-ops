# Architektur — incus-ops v0.2

## 1. Anforderungen und Nicht-Ziele

Der Zielhost betreibt Incus direkt auf Debian mit Kairos. `incus-ops` verwaltet native OCI-Instanzen, Systemcontainer und VMs ausschließlich über die Incus-API. Es unterstützt kontinuierlichen Pull, Drift-Korrektur bei unveränderter Git-Revision und Startzeitauflösung expliziter Secret-Referenzen bei unveränderten OCI-Images. Workloads benötigen dafür keine statischen Zugangstokens. Persistente Daten bleiben erhalten und der verwaltete Zustand muss nach einem Neustart rekonstruierbar sein. Klare Fehler, sichere Wiederherstellung und native API-Optionen halten den Betrieb überschaubar. Scheduling, HA, ReplicaSets, Services, allgemeine Admission, externe Control-Plane-Dienste, eigener API-Server, CRDs, Helm/Compose als Laufzeit, Kubernetes-Kompatibilität, automatische Live-Rotation und Multi-Host liegen außerhalb des Umfangs. Der Betreiber entscheidet, welche lokalen Dienste GitOps verwaltet. [Plattformentscheidung in ADR-001](../adr/001-incusos.md)

> Hinweis: [ADR-038](../adr/038-operator-control-api.md) und der [Operator-Control-API-Vertrag](CONTROL-API.md) ergänzen die Zielarchitektur um eine schmale, authentifizierte ConnectRPC-Steuerungsschnittstelle direkt im Reconciler (OIDC Device Auth oder mTLS-Fallback) für Live-Status, Journal, Event-Stream und explizite Reconcile-Trigger; generische CRUD- oder Out-of-Band-Apply-APIs bleiben ausgeschlossen.

## 2. Systemkontext

```mermaid
flowchart TD
  G[Git repository] -->|pull HTTPS/SSH| R[reconcile / COSI]
  D[Doppler] -->|TLS, scoped token| R[reconcile]
  R -->|pinned TLS + Incus API| I[Incus daemon]
  I -->|lifecycle WebSocket + REST reads| R
  R -->|atomic policy bundle + ack| B
  B -->|per-workload Unix socket| W[init then exec application]
  I --> W
  I --> V[HAOS VM]
  I --> C[system containers]
```

Der Incus-Daemon verwaltet die lokalen Instanzen, Netzwerke und Storage Pools. Reconciler und Broker laufen als zwei unabhängige native OCI-Instanzen auf diesem Daemon und verwenden getrennte PID- und Netzwerk-Namespaces. Der Init-Wrapper verwendet dieselbe Release-Version und läuft in der jeweiligen Workload. Die nativen Autostart- und Restart-Optionen werden auf dem Zielsystem geprüft. VictoriaMetrics und Grafana sind eigenständige Referenzworkloads. Für die Entwicklung können die Managementrollen als lokale Prozesse laufen. Ein separates IncusOS-System dient der Kompatibilitätsabnahme.

External serverless applications, hosted CI and hosted services are outside the reconciler MVP. Home Assistant OS is an example of a persistent VM independent of Git and the broker; native applications can manage Zigbee/MQTT. sing-box egress and Tailscale management access are separate optional workloads.

## 3. Rollen / Prozesse

Im vereinbarten Zielvertrag übernimmt ein laufender Reconciler genau ein deklariertes Projekt, dessen serverweite Pools, das Management-Deployment und die Workloads aus derselben Git-Quelle. Das lokale Bootstrap ist ein einmaliger CLI-Aufruf mit resumierbarer Übergabe an den alleinigen Writer. Die folgenden drei Laufzeitrollen bleiben bestehen. [Bootstrap und Übergabe](OPERATIONS.md#zielvertrag-für-lokalen-bootstrap-und-übergabe)

| Rolle | Eintrittspunkt | Eingaben | Ausgaben / Rechte |
|---|---|---|---|
| Reconciler | `incus-ops reconcile --config /config/reconcile.yaml` | Git, Incus API, eigenes Journal | Native Ressourcen, Policy-Bundles; Git-Credential, Incus-TLS-Identität |
| Broker | `incus-ops broker --config /config/broker.yaml` | Policy-Bundles, vom Reconciler gepushtes Material | Pro Workload ein UDS, Ack, Secret-Antworten; kein Git-, Incus- oder Provider-Credential |
| Init | `/ops-init/incus-ops-init init -contract /ops-launch/contract.json` | Launch Contract, eigener Socket | Environment und `exec` im ursprünglichen USER/CWD; kein Git/Doppler/Incus-Credential |

CLI-Flags in Entwurfsform. Hilfsbefehle `validate`, `plan`, `status`, `version` und `render` als nicht dauerhaft laufende Subcommands; keine zusätzlichen Rollen oder Services. `plan` ausschließlich lesend; keine impliziten Mutationen beim Validieren. Ein Containerimage mit festem Binary-Pfad und Standardentrypoint; Rollen als Argument. Ein statisches Binary pro Architektur mit reproduzierbarer Version, SBOM, signiertem Release-Image und Digest. Init-Verteilung separat als versioniertes Read-only-Artefakt, siehe Secrets. Keine Shell als Voraussetzung. Broker und Reconciler getrennte Fehler-/Restart-Domänen.

Der Reconciler enthält verbindlich einen `IncusObserverController` als alleinigen Publisher typisierter COSI-Observations. Native Lifecycle-Events invalidieren gezielt den Live State, REST bestätigt ihn; COSI mapped inputs treiben die Reconciliation. Periodischer vollständiger Resync und Recovery nach Streamverlust sind verpflichtend. Siehe [Observer-Vertrag](RECONCILIATION.md#3-incusobservercontroller) und [ADR-004](../adr/004-cosi-gitops.md).

## 4. Modulstruktur

Modulwurzel: `projects/incus-ops/`.

```text
cmd/incus-ops/              CLI und Rollen-Wiring
api/v1alpha1/              Envelope, Spec, Validierung, Schema
internal/source/           Git, immutable revision cache
internal/manifest/         strict decode, compile, dependencies
internal/reconcile/        COSI resource types, controllers
internal/incus/            typed client adapter, capabilities, observation
internal/inventory/        journal, migration, crash recovery
internal/ownership/        three-way merge, adoption, prune planning
internal/launch/           OCI image metadata/argv and contract rendering
internal/broker/           policy store, socket listeners, protocol
internal/provider/doppler/ HTTP provider; narrow interface
internal/initexec/         fetch, env merging, exec
internal/telemetry/        structured redacted status
internal/testkit/          fake Incus, fake provider, fixture repo
```

Go-Modulversionen pinnen: Incus Client und API aus demselben Modulrelease, COSI Runtime, go-git und YAML-Parser. Der Reconciler nutzt go-git im selben Binary für authentifizierte, ressourcenbegrenzte HTTPS-Fetches. OCI Metadaten bevorzugt über native Incus-Erzeugung und danach gelesene Konfiguration, Registry-Client nur falls nötig. Keine Versionsnummer erfinden: Capability-Matrix gegen konkretes IncusOS-Release vor Implementierungsfreeze; mindestens gepatchtes Release mit Volume-Subpaths und OCI Overrides. Der bisherige `/v6` Import ist ein historischer Verweis, Go-Modulpfad der gewählten Hauptversion prüfen.

## 5. Persistenz und Autorität

| Zustand | Autorität | Ablage |
|---|---|---|
| Desired state | Git commit | read-only Snapshot im Reconciler, zuletzt gültiger Commit im Cache |
| Actual state | Incus | native API, niemals aus COSI ableiten |
| Runtime derived state | COSI | in-memory, neu erzeugbar |
| Ownership und Operation intents | Reconciler | lokales privates Volume, atomare Transaktionen |
| Broker binding policy | Reconciler | gemeinsam genutztes Control-Volume, Broker read-only |
| Broker acknowledgement | Broker | eigener Kontrollpfad, Reconciler read-only |
| Secret values | Doppler und laufende Prozesse | online-only baseline: RAM (Environment); proposed opt-in encrypted broker cache per ADR-015 |
| Bootstrap credentials | Administrator | private persistente Management-Volumes, verschlüsselter Host-Storage |
| Workload-Daten | Workload | getrennte native Volumes, HAOS-Rootdisk |

Journal ist ausdrücklich kein externer State Store. Standardvorschlag: embedded bbolt für atomare Commit-/Operation-Records; alternativ kleine atomare Dateien bei gleichem Crash-Vertrag. Keine abgeleiteten Reconciler-COSI-States oder Secret-Werte im Reconciler persistieren; ein separater verschlüsselter Broker-Cache bleibt eine explizite spätere Option nach ADR-015. Journalverlust führt zu read-only/Adoption-Recovery, niemals automatischem Prune. Ressourcenmarker helfen Rekonstruktion, ersetzen kein verlustfreies Feld-Inventar. Persistentes Broker-Policy-Bundle enthält nur Referenzen, Generation und Listener-IDs, keine Werte; bei Broker-Neustart auch ohne Reconciler verfügbar. Ohne gültiges Bundle keine Secret-Auslieferung.

## 6. Fehlergrenzen

Git offline: bereits laufende Dienste bleiben unverändert; zuletzt erfolgreich akzeptierter Snapshot kann nichtdestruktive Drift-Korrektur erlauben; kein Pruning, solange kein frischer erfolgreicher Fetch. Incus offline: keine Mutationen, Status Unknown, retry. Broker offline: bestehende Prozesse laufen; neue Secret-gebundene Prozesse starten nicht, bis Broker erreichbar. Doppler offline: analog, online-only baseline ohne Secret-Fallback; ADR-015 beschreibt die vorgeschlagene, noch nicht validierte Ausnahme. HAOS und nicht gebundene Dienste bleiben unabhängig. Wiederanlauf nach Host-Reboot: Broker bindet aus validierter persistenter Policy, Init wartet begrenzt, Reconciler initialisiert Inventar und synchronisiert. Readiness ist nicht mit Startpriorität gleichzusetzen. Keine Endlosschleife schneller Crash-Restarts; Restart-Policy und Backoff praktisch verifizieren.

## 7. Betriebs- und Trust-Grenzen

Single-user trusted Git author und Host-Admin; ein Reconciler, kein Leader Election. Reconciler hat effektive Rechte zur Workload-Erstellung und kann damit auch Socket-Capabilities zuordnen. Ein kompromittierter Reconciler ist deshalb nicht durch den Broker von Secrets abgeschirmt. Broker hat hostweit begrenztes Doppler-Lesetoken; eine Broker-Kompromittierung betrifft alle Secrets seines Config-Scope. Workloads unprivilegiert und ohne Management-API, Policy- und Credential-Volumes. Keine Zusicherung gegen Root/Kernel-Exploits, privilegierte Container oder bösartige Administratoren. Die Incus-API ist über das private Managementnetz mit TLS-Clientzertifikaten erreichbar. Project-Beschränkungen und Least Privilege in OPERATIONS/SECRETS.

## 8. Qualitätsziele

Konvergenz nach gültigem Git-Commit typischerweise innerhalb eines Poll-Intervalls plus tatsächliche Incus-Operationsdauer (Vorgabe 60 s Poll, nicht Garantie). Drift-Events sollen schnell nachführen; vollständiges Resync alle 5 min als Sicherheitsnetz. Zwei gleichzeitige Incus-Mutationen als Default; serialisiert pro nativer Identität. Keine API-Schreiboperation bei identischem effektivem Managed State. Keine unbeabsichtigten Ressourcenlöschungen. Ohne Internet muss HAOS funktionieren; Secret-gebundene Dienste sind in der Online-Baseline bewusst fail-closed; optionaler Offline-Cache erfordert explizites Opt-in und die Tests aus ADR-015. Zielbudget Management zusammen <256 MiB im normalen Idle, nicht gemessen; Resource Limits erst nach Profiling setzen. Keine stillen Fallbacks auf schwächere Security.

## 9. External integrations and deployment boundaries

- [Monitoring (ADR-017)](../adr/017-monitoring.md): VictoriaMetrics single-node directly scrapes Incus and both permanent incus-ops roles; Grafana reads its Prometheus-compatible API. No additional metrics daemon required.
- [Native OIDC (ADR-018)](../adr/018-oidc.md): later human authentication via Cloudflare as IdP with DNS-only origin, subject to private reachability, grant compatibility and negative authorization tests; machine TLS credentials and break-glass remain independent.
- [Incus MCP (ADR-019)](../adr/019-mcp-portal.md): later deployment of upstream nikitatsym/incus-mcp behind an authenticated private portal/tunnel. Tunnel design TBD; no public backend and no fourth binary role.
- [sing-box (ADR-016)](../adr/016-sing-box.md): remote Internet egress is not administrative Tailscale access. Existing client behavior is a private deployment migration contract.
- [Offline cache (ADR-015)](../adr/015-offline-cache.md): proposed broker-private encrypted COSI storage; never an implicit bypass of revocation or provider auth failures.

Public source and reusable contracts are in this repository; deployment-specific topology, credentials and operator evidence stay private. The architecture is a design, not an assertion of deployed behavior.

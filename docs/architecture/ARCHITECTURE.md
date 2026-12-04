# Architektur — incus-ops v0.2

## 1. Anforderungen und Nicht-Ziele

MUSS: Single-Host IncusOS ohne Shell/Host-Hooks; deklarative Verwaltung von OCI, Systemcontainern und VMs; kontinuierlicher Pull und Drift-Korrektur auch ohne Git-Änderung; explizite Secret-Referenzen mit Startzeitauflösung ohne statische Workload-Tokens; bestehende OCI-Images unverändert; persistenten Datenverlust verhindern; nach Reboot rekonstruierbar; keine externen Control-Plane-Dienste. SOLL: minimaler Betrieb, klare Fehler und sichere Wiederherstellung, native API-Optionen ohne eigene DSL für alle Incus-Features. NICHT: Scheduling, HA, ReplicaSets, Services, allgemeine Admission, eigener API-Server, CRDs, Helm/Compose als Laufzeit, Kubernetes-Kompatibilität, automatische Live-Rotation, Multi-Host. Kein Zwang, alle lokalen Dienste durch incus-ops zu verwalten.

## 2. Systemkontext

```mermaid
flowchart TD
  G[Git repository] -->|pull HTTPS/SSH| R[reconcile / COSI]
  D[Doppler] -->|TLS, scoped token| B[broker]
  R -->|pinned TLS + Incus API| I[Incus daemon]
  I -->|lifecycle WebSocket + REST reads| R
  R -->|atomic policy bundle + ack| B
  B -->|per-workload Unix socket| W[init then exec application]
  I --> W
  I --> V[HAOS VM]
  I --> C[system containers]
```

IncusOS auf dem reference host (RAM/SSD/CPU noch messen). Incus verwaltet alle Instanzen, Netzwerk und ZFS-Pool; native Autostart/Restart-Optionen werden gegen das Release geprüft. Zwei Management-OCI-Instanzen laufen unabhängig. Keine gemeinsame PID-/Network-Namespace-Annahme. Ein Release, gleiche Version für Managementrollen und Wrapper. Keine zusätzliche dauerhafte Kernkomponente außer diesen beiden Prozessen. VictoriaMetrics und Grafana sind der gewählte Monitoring-Stack für die Referenzinstallation; MCP bleibt eine spätere Integration. Beides sind separate Workloads, keine Runtime-Abhängigkeiten. Die Rollen können für Entwicklung auch nativ laufen.

External serverless applications, hosted CI and hosted services are outside the reconciler MVP. Home Assistant OS is an example of a persistent VM independent of Git and the broker; native applications can manage Zigbee/MQTT. sing-box egress and Tailscale management access are separate optional workloads.

## 3. Rollen / Prozesse

| Rolle | Eintrittspunkt | Eingaben | Ausgaben / Rechte |
|---|---|---|---|
| Reconciler | `incus-ops reconcile --config /config/reconcile.yaml` | Git, Incus API, eigenes Journal | Native Ressourcen, Policy-Bundles; Git-Credential, Incus-TLS-Identität |
| Broker | `incus-ops broker --config /config/broker.yaml` | Policy-Bundles, Doppler-Credential | Pro Workload ein UDS, Ack, Secret-Antworten; kein Git/Incus-Credential |
| Init | `incus-ops init --contract /opt/incus-ops/launch.json` | Launch Contract, eigener Socket | Environment und `exec` im ursprünglichen USER/CWD; kein Git/Doppler/Incus-Credential |

CLI-Flags in Entwurfsform. Hilfsbefehle `validate`, `plan`, `status`, `version` und `render` als nicht dauerhaft laufende Subcommands; keine zusätzlichen Rollen oder Services. `plan` ausschließlich lesend; keine impliziten Mutationen beim Validieren. Ein Containerimage mit festem Binary-Pfad und Standardentrypoint; Rollen als Argument. Ein statisches Binary pro Architektur mit reproduzierbarer Version, SBOM, signiertem Release-Image und Digest. Init-Verteilung separat als versioniertes Read-only-Artefakt, siehe Secrets. Keine Shell als Voraussetzung. Broker und Reconciler getrennte Fehler-/Restart-Domänen.

Der Reconciler enthält verbindlich einen `IncusObserverController` als alleinigen Publisher typisierter COSI-Observations. Native Lifecycle-Events invalidieren gezielt den Live State, REST bestätigt ihn; COSI mapped inputs treiben die Reconciliation. Periodischer vollständiger Resync und Recovery nach Streamverlust sind verpflichtend. Siehe [Observer-Vertrag](RECONCILIATION.md#3-incusobservercontroller) und [ADR-004](../adr/004-cosi-gitops.md).

## 4. Modulstruktur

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

Go-Modulversionen pinnen: Incus Client und API aus demselben Modulrelease; COSI Runtime und YAML-Parser; go-git nur wenn Auth/host-key handling und resource limits passen, sonst Git executable im Reconciler-Image (kein Host-Git). OCI Metadaten bevorzugt über native Incus-Erzeugung und danach gelesene Konfiguration, Registry-Client nur falls nötig. Keine Versionsnummer erfinden: Capability-Matrix gegen konkretes IncusOS-Release vor Implementierungsfreeze; mindestens gepatchtes Release mit Volume-Subpaths und OCI Overrides. Der bisherige `/v6` Import ist ein historischer Verweis, Go-Modulpfad der gewählten Hauptversion prüfen.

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

Single-user trusted Git author und Host-Admin; ein Reconciler, kein Leader Election. Reconciler hat effektive Rechte zur Workload-Erstellung und kann damit auch Socket-Capabilities zuordnen. Ein kompromittierter Reconciler ist deshalb nicht durch den Broker von Secrets abgeschirmt. Broker hat hostweit begrenztes Doppler-Lesetoken; eine Broker-Kompromittierung betrifft alle Secrets seines Config-Scope. Workloads unprivilegiert und ohne Management-API, Policy- und Credential-Volumes. Keine Zusicherung gegen Root/Kernel-Exploits, privilegierte Container oder bösartige Administratoren. IncusOS-Management über vorhandene TLS-Clientzertifikate (keine neue Workload-PKI), API auf privatem Netz. Project-Beschränkungen und Least Privilege in OPERATIONS/SECRETS.

## 8. Qualitätsziele

Konvergenz nach gültigem Git-Commit typischerweise innerhalb eines Poll-Intervalls plus tatsächliche Incus-Operationsdauer (Vorgabe 60 s Poll, nicht Garantie). Drift-Events sollen schnell nachführen; vollständiges Resync alle 5 min als Sicherheitsnetz. Zwei gleichzeitige Incus-Mutationen als Default; serialisiert pro nativer Identität. Keine API-Schreiboperation bei identischem effektivem Managed State. Keine unbeabsichtigten Ressourcenlöschungen. Ohne Internet muss HAOS funktionieren; Secret-gebundene Dienste sind in der Online-Baseline bewusst fail-closed; optionaler Offline-Cache erfordert explizites Opt-in und die Tests aus ADR-015. Zielbudget Management zusammen <256 MiB im normalen Idle, nicht gemessen; Resource Limits erst nach Profiling setzen. Keine stillen Fallbacks auf schwächere Security.

## 9. External integrations and deployment boundaries

- [Monitoring (ADR-017)](../adr/017-monitoring.md): VictoriaMetrics single-node directly scrapes Incus and both permanent incus-ops roles; Grafana reads its Prometheus-compatible API. No additional metrics daemon required.
- [Native OIDC (ADR-018)](../adr/018-oidc.md): later human authentication via Cloudflare as IdP with DNS-only origin, subject to private reachability, grant compatibility and negative authorization tests; machine TLS credentials and break-glass remain independent.
- [Incus MCP (ADR-019)](../adr/019-mcp-portal.md): later deployment of upstream nikitatsym/incus-mcp behind an authenticated private portal/tunnel. Tunnel design TBD; no public backend and no fourth binary role.
- [sing-box (ADR-016)](../adr/016-sing-box.md): remote Internet egress is not administrative Tailscale access. Existing client behavior is a private deployment migration contract.
- [Offline cache (ADR-015)](../adr/015-offline-cache.md): proposed broker-private encrypted COSI storage; never an implicit bypass of revocation or provider auth failures.

Public source and reusable contracts are in this repository; deployment-specific topology, credentials and operator evidence stay private. The architecture is a design, not an assertion of deployed behavior.

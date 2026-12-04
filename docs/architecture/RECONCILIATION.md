# GitOps und COSI Reconciliation

## 1. Git-Source und Commit-Aktivierung

Bootstrap-Konfiguration außerhalb Git (nicht an Workload delegierbar), Beispiel:

```yaml
server:
  endpoint: https://incus.lan:8443
  serverCertificateFile: /credentials/server.crt
  clientCertificateFile: /credentials/client.crt
  clientKeyFile: /credentials/client.key
source:
  id: home
  url: https://github.com/example/incus-homelab.git
  ref: refs/heads/main
  path: manifests/home
  project: home
  interval: 60s
  credentialsFile: /credentials/git
policy:
  prune: false
  fullResync: 5m
  maxConcurrentMutations: 2
```

Schema dieser Bootstrap-Datei ist getrennt von Manifest API. Genau ein Source im MVP. Auth via read-only Repo deploy key (SSH mit pinned known_hosts) oder fine-grained read-only GitHub token via HTTPS; kein Secret in URL, CLI args oder Logs. Git commit SHA festhalten, fetch in bounded Context; Worktree außerhalb Credential-Verzeichnissen, keine Hooks, keine Submodule-Rekursion, keine LFS-Ausführung oder dynamischen Generatoren. Branch-Protection und CI-Validate empfohlen; optional signierte Commits später, kein stilles Trust-by-first-use. Repo-Write-Zugriff ist praktisch Deployment-Admin, daher menschliche Review-Grenze. Tags oder commits pinnen; force-push als neue Revision grundsätzlich nur bei explizit gesetzter Policy zulassen, sonst blockieren; Rollback bevorzugt revert commit.

Ablauf: fetch → resolve SHA → immutable Snapshot → strict decode alle Dokumente → statische Schema-/Scope-/Policy-Validierung → globale Referenz-/DAG-Prüfung → Capability-/Ownership-Preflight → transaktional Revision und normalisierte desired specs als aktiv markieren → Runtime publish. Ein ungültiges Dokument macht die Kandidatenrevision ungültig; zuletzt akzeptierter Snapshot bleibt aktiv. Kein partielles Anwenden ungültiger Revisionen; die **Ausführung** gültiger Revisionen ist trotzdem nicht atomar über mehrere Incus-Objekte. Status trennt `fetchedRevision`, `acceptedRevision`, `convergedRevision`. Empty-Snapshot oder unerwartet stark sinkende Ressourcenanzahl explizit blockieren bis genehmigt. Keine Löschung aus fehlgeschlagenem Fetch, Parsing, unbekanntem Kind oder Teillinventar. Persistierter Snapshot enthält keine Secret-Werte; falls Git ausfällt, zuletzt bestätigten Snapshot nur für nichtdestruktive Korrektur verwenden, Prune blockiert.

## 2. COSI Runtime und Resource Graph

COSI State nicht öffentlich exponieren. Namespace `ops` und stabile IDs aus native identity; COSI resources als getypte DTOs, nicht zwangsläufig identisch mit Manifest-Typen. Versionsnummer/ResourceVersion der COSI-Engine ist nicht Git-Generation. `desiredHash` pro Ressource; `revision` global; generation als Journal-Counter nur wenn benötigt. In-Memory State kann bei Start komplett neu befüllt werden. Keine Secret-Werte in COSI.

| Controller | Eingänge | Ausgänge | Ausführungsmodell |
|---|---|---|---|
| GitSource | Bootstrap, Timer | GitRevisionCandidate | Controller (periodischer Trigger) |
| Manifest | Candidate, CapabilitySnapshot | ValidatedRevision, DesiredResourceSet | Controller (ganzer Snapshot) |
| IncusObserver | REST reads, WS events, resync timer | ObservedInstance/Volume/Profile/Network, Coverage | Controller (full + targeted) |
| DependencyPlanner | AcceptedRevision, observed, inventory | ResourceIntent / DAG readiness | Controller (globaler Plan) |
| Binding | BindingSpec + InstanceIntent | BindingState, LaunchContractRef | QController je Binding; Broker-ACK |
| ResourceReconciler | ResourceIntent, observed, dependency, BindingState | AppliedResource, ActionStatus | QController je native key |
| Status | Intent, AppliedResource, SourceStatus, coverage | ResourceStatus / Summary | Controller, read-only |

Output Ownership je Typ exklusiv, keine zwei Controller schreiben dieselbe Statusressource. Mapped Inputs für Observer-/Binding-/Dependency-Events; QController-Key = native identity, Queue concurrency zwei; externer Lock pro Key inkl. Rebuild und Delete. COSI QController bietet InputQPrimary/InputQMapped und per-item Retry; Source/Observer verwenden externe Trigger im normalen Controller. `StartTrackingOutputs`/`CleanupOutputs` nur für abgeleitete Ressourcen ohne Finalizer, niemals Incus-Löschsemantik daran koppeln. Finalizer für Bindings/managed Teardown im RAM, zusätzlich persistierte Journal-Phasen, da RAM-Finalizer bei Crash verschwinden. Journal ist Authority für externe Side Effects; COSI ist Scheduling/Dependency Engine. Kein Fake von Kubernetes `ownerReferences` oder server-side apply.

Atomic snapshot publication: erst alle DesiredResources unter Kandidatenrevision erstellen, dann `ActiveRevision` Pointer umschalten; alte Outputs erst nach Pointerwechsel entfernen. Controller liest Snapshot immer konsistent anhand Revision-ID; superseded intent vor jedem API-Write neu prüfen; laufende Operation nicht blind abbrechen, anschließend reobserve. Abhängigkeiten über explizites dependsOn plus native Profile/Volume/Network refs und Binding. Zyklus als Validierungsfehler mit Pfad. Fehlende externe Dependency blockiert nur abhängiges Objekt, nicht unabhängige Ressourcen. `Ready` bedeutet infra-konvergiert (Incus Running wenn verlangt, Broker ACK), nicht HTTP-App-Gesundheit. Keine readiness polling DSL im MVP; optional native/extern überwachte Checks später.

## 3. Observer

Subscribe `/1.0/events` Lifecycle via offiziellem Client; Coverage pro Projekt/Kind mit letzter erfolgreicher Vollinventur. Ereignisse nur als Invalidierung, keine vollständigen Zustandsobjekte daraus synthetisieren. Start: subscribe, list, reconcile gepufferte Keys bzw. unmittelbar relist nach Snapshot; race mit Events durch second pass. Bei Disconnect Coverage Unknown, reconnect mit bounded jitter, vollständiger relist, dann Writes wieder freigeben. Periodisch alle fünf Minuten vollständiges List/Get, auch ohne Events. Event-Dedupe/Coalesce; bei Overflow relist. Lifecycle-Events können unter Projekt-Filter und eingeschränkter TLS-Identität unvollständig sein; E2E überprüfen. `GET` vor Write unabhängig vom Cache. 404 als absent nur bei erfolgreicher autorisierter Anfrage; 403, timeout, 5xx nicht als absent interpretieren. Events durch eigene Writes führen zu No-op nach erneutem Vergleich.

## 4. Ownership und Drift

MVP: **field-scoped three-way merge** für native `config`, `devices` und optionale skalare/Listenfelder; kein Anspruch auf Kubernetes SSA-Konfliktsemantik. Native API liefert häufig vollständige Put-Struktur, also aus `Writable()`/frischem GET bilden, explizite managed Werte überschreiben, ungeowned erhalten, imperative Update-Felder stets leeren/auslassen. Config-Ownership pro Key; Device-Ownership zunächst pro Device-Name als atomare Map (nicht pro Option); Profiles-Liste atomar und geordnet; explizit leere Liste unterscheidet sich von abwesend. Vergleiche lokale Config/Devices, nicht expanded config; native Profile-Defaults und `volatile.*`, `image.*`, server-generated MAC usw. aus Desired-Projektion ausfiltern. Device mit geerbtem Namen kann native Overrides auslösen; Profile-Konflikte vor Apply erkennen; Profile-Removal nicht als lokale Device-Löschung interpretieren.

| desired D | last applied A | live L | Aktion |
|---|---|---|---|
| Key vorhanden, L gleich D | beliebig | gleich | no-op, Ownership nur bei bestätigter Übernahme |
| Key vorhanden, L ungleich D | owned | abweichend | Drift reparieren, sofern Policy erlaubt |
| Key neu in D | unowned | abweichend | Konflikt; nur explizites claim/adopt erlaubt |
| Key nicht mehr in D | owned | beliebig | Key entfernen, soweit sicher; Journal-Ownership danach entfernen |
| Key nicht in D | unowned | beliebig | erhalten |

Serverseitige Normalisierung (units, leere Maps, defaults, booleans in Stringmaps) adapter-spezifisch; Hash über gewünschte Projektion plus erwartete normalisierte Managed Projection; wenn API den Wert nach Write normalisiert und nicht äquivalent erkennbar ist, blockieren nach begrenztem Retry statt permanenter Schreibschleife. Fehlende native Config-Keys im GET können effektive Defaults bedeuten; lokale explizite Ownership muss dennoch konsistent bleiben. Security-sensitive/native Escape-Hatch-Keys siehe Secrets/Operations.

Ownership marker in `user.incus-ops.owner`, `.source`, `.resource-id`, `.desired-hash` (wo native `user.*` unterstützt; pro Kind prüfen). Keine Secret-Werte. Bei Objekten ohne markerfähige Config nur Journal-Ownership und explizite UID/Fingerprint-Bindung; kein automatisches Pruning. Ressourcen-ID zufällig generiert, unabhängig vom Namen, in Journal und API marker (keine Wiederverwendung bei neuem Create). Marker dienen Crash-Recovery, nicht als Trust Boundary gegen Admin. Ein existierendes unmarkiertes Objekt wird nie automatisch adoptiert. `adopt` manueller CLI-Schritt: read-only plan, exakte Identität/Fingerprint prüfen, explizite Bestätigung, Anfangsbaseline übernehmen und Marker mit ETag setzen. Unbekannter Marker oder fremde Owner-ID = Conflict. Manuelles Löschen und neu Erstellen unter gleichem Namen erzeugt ein neues unowned Objekt und wird nicht überschrieben; wenn Objekt fehlt, Wiederherstellung nur gemäß Lifecycle-Policy (persistente Rootdisk/Volume nicht als leere Ersatzinstanz erzeugen).

## 5. Algorithmus und Crash-Protokoll

```text
reconcile(key, revision):
  validate current active revision & coverage
  lock key; read live + ETag; read journal
  recover any pending action by re-reading object and operation
  verify owner / adoption / lifecycle policy
  ensure dependencies, binding, wrapper and image prerequisites
  compute normalized managed projection & safe delta
  if unsafe or conflict -> Blocked, no mutation
  if no delta -> update status only
  else persist intent (id, preconditions, revision, action, desired projection)
       invoke native Create/Update/State/allowed Rebuild with ETag where supported
       wait async operation bounded, re-read; verify postcondition
       commit last-applied ownership + observed result atomically; clear intent
  requeue if revision changed or transient error
```

Persist Intent vor Side Effect. Bei Timeout nicht automatisch erneut erstellen oder zerstören: GET/Operation-Status, Marker und Postcondition prüfen. Create mit deterministischem nativen Namen und vorab erzeugter Resource-ID; Konflikt 409 nach Create kann Erfolg eines abgebrochenen Request sein, nur bei Marker-/Identity-Match als Erfolg akzeptieren. ETag/If-Match wo endpoint unterstützt; 412 re-read + Replan. Kein unbedingtes Update als Fallback. Für Operationen ohne ETag nur unterstützte, im MVP vertrauenswürdige Single-Writer-Umgebung; destruktive Operationen bei nicht prüfbarer Identität blockieren. Operation-ID persistieren sobald verfügbar; nach Prozessverlust auch ohne ID über Postcondition entscheiden. Keine Side-Effect-Retry-Schleife bei ungeklärtem Zustand; `RecoveryRequired` und manuelle Diagnose. Controller-Retries exponential + jitter (z.B. 2s bis 2min), blocked spec bis Event/periodic resync, API rate-limit beachten. Global pause stoppt neue Writes, wartet laufende Operationen oder markiert uncertain; Broker/Workloads laufen weiter.

Journal-Schema: `schemaVersion`, controller/server UUID, source ID, active revision/snapshot, resource key, native marker ID, owned field paths, last applied canonical nonsecret values, appliedHash, lifecycle class, action records (phase `Prepared`, `Submitted`, `Verified`, `Committed`, `Uncertain`), operation id, pending prune; transaktionale Migration und Backups. Keine beliebigen unredacted native response bodies (können Secret-Config enthalten), keine URLs mit Zugangsdaten. Start nach DB-Korruption: keine Mutationen oder Prunes, read-only Diagnose, restore/adopt. Schema-Inkompatibilität = refuse start; kein automatisches Downgrade der DB.

## 6. Image- und Power-Lifecycle

Git enthält gewünschte immutable OCI image digest; Renovate oder CI aktualisiert Referenz. Tag-only im Dev zulässig, im MVP keine periodische Tag-Überwachung: Image-Version folgt Git, nicht Registry Drift; native Incus Image Cache/Auto-Update nicht als Workload-Rollout interpretieren. Resolve platform digest und nativen image fingerprint, persist mapping; Registry auth ausschließlich Reconciler-/Incus-seitig, kein Secret in API Source-URL oder Manifest. Private Registry-Pull als separater PoC; initial public images. Bei Image-Wechsel gilt:

1. `Manual` oder persistent root: report `ImageUpdatePending`, keine Rootdisk-Änderung. HAOS Guest-Updates nicht gegen ursprüngliches Image zurückrollen.
2. `RecreateRoot` + `Disposable` OCI: vorab neues Image importieren, native Fähigkeit/Format prüfen, LaunchContract vorbereiten, sicherstellen dass notwendige Nutzdaten auf expliziten Custom Volumes liegen und keine Snapshots existieren (Incus Rebuild kann Snapshots nicht erhalten). Backup/rollback policy im Plan vermerken; stoppen, rebuild via native API nur auf bestätigtem Weg, neue native Metadaten auslesen, neue Wrapper-/Binding-Konfiguration verifizieren, starten. Rebuild wipe ist bewusst opt-in, kein Workload-Rollout ohne Downtime versprechen. Keine Default-DELETE+CREATE-Kette, falls Rebuild nicht unterstützt. Marker und Custom Volume Attachments erhalten/verifizieren; bei ungeklärter Operation blockieren. Keine zwei gleichzeitig laufenden Instanzen auf demselben schreibbaren Datenvolume.
3. Falls App nicht startet: Status Failed, kein endloser Neu-Rebuild. Rückkehr zu vorherigem Digest nur durch Git-Revert, das wieder Rootdisk ersetzt; Datenbankschemata werden dadurch nicht zurückgerollt. Stateful App muss vor Update eigenes kompatibles Backup haben.

Hot-update-fähige Felder mit dokumentierter Capability-Liste anwenden; für Cold-Changes geplanten Stop/Update/Start nur bei expliziter `allowRestart` (Default false für VM/Persistent, true für disposable OCI als Vorschlag). Kein automatischer Restart bei unklarer Live-Update-Fähigkeit. Start erst wenn Binding-Policy ACK und Contract installiert. Manual `incus start` kann Broker nicht umgehen, weil init im tatsächlichen OCI entrypoint; Admin kann das natürlich ändern und ist trusted. Event-only kann kurzzeitige Drift nicht verhindern (keine Admission). Für GitOps-only power state kein hektisches Re-Start bei fehlendem Broker; feste retry budgets und readiness conditions. `Running` prüft Incus state, nicht App readiness.

## 7. Pruning und Removal

Global `prune=false` default. Bei Entfernen eines Manifests bleibt Objekt mit `Orphaned/Retained` im Journal und in Incus, solange nicht explizites Delete opt-in UND global prune ON UND erfolgreich validierter frischer Git-Snapshot UND vollständige Inventory Coverage. Sicherheitsvorschlag: erster MVP ausschließlich `Retain`; Delete erst nach separatem Milestone mit Plan und manueller Zustimmung pro SHA+Resource-ID. Keine Prune aus Revisionswechsel mitten in laufender Operation, nie aus COSI Cleanup. VM/Volume/Pool/Project und Managementinstanzen grundsätzlich geschützt. Dependency-Reverse-Order (Instance stop/delete vor Volume, letzteres immer retain), UsedBy-Prüfung; Fremdabhängigkeiten blockieren. Binding-Removal als eigene Security-Operation: sofortige Revocation vor Weiterbetrieb bzw. Stop; kein automatisches Wiederaktivieren aus alter Policy. Retained Workload mit SecretBinding benötigt explizit entschiedenen Weiterbetrieb: nach Entnahme aus Git standardmäßig stoppen/revoke statt unverwaltet Secrets weiter ausliefern; laufende Secrets können nicht zurückgerufen werden. Bei Retain ohne Binding keine Stop-Aktion. Löschschutz `security.protection.delete` nicht automatisch abschalten.

## 8. Status

Conditions: `Accepted`, `DependenciesReady`, `SecretsReady`, `Applied`, `Ready`, `Degraded`, `Drifted`, `PrunePending`, `RecoveryRequired`; Type/Status True|False|Unknown, stable reason code, bounded sanitized message, lastTransitionTime bei tatsächlicher Statusänderung, observedRevision/hash. Global summary listet Fetch/Accept/Converge, coverage, queue/backoff, management version. CLI status liest atomar exportiertes JSON aus Reconciler-Volume via Incus file API oder später private read-only endpoint; kein öffentlicher HTTP-Server erforderlich. Prometheus-compatible metrics required for observability integration (ADR-017), initially reconcile duration, operation count/error, source age, blocked count, broker request latency/error, keine secrets/hochkardinalen IDs in labels.

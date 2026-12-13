# GitOps und COSI Reconciliation

## Fachliches Zielmodell

Die [Prüfung ohne Operationsjournal](JOURNAL-FREE.md) trennt bestätigte Invarianten von offenen Garantien. Das [Architektur-Review](RECONCILIATION-REVIEW.md) vergleicht den heutigen Code mit diesem Modell und empfiehlt einen gemeinsamen Abgleich für Normalbetrieb und Wiederanlauf.

Die folgenden Beispiele erläutern [ADR-043](../adr/043-resource-lifecycle.md) für deklarierte Instanzen und StorageVolumes. Die folgenden Abschnitte ab „Git-Source und Commit-Aktivierung“ dokumentieren den bisherigen Stand. Insbesondere gelten die neuen Löschregeln noch nicht im laufenden System. Begriffe stehen im [Glossar](../../GLOSSARY.md).

Git bestimmt die deklarierbare Konfiguration. Incus zeigt, welche Ressourcen vorhanden sind und wie sie tatsächlich konfiguriert sind. Der deklarierte Name gehört zur Identität. Die Tracking-ID erlaubt die Zuordnung auch bei abweichendem Incus-Namen.

| Situation | Erwartetes Ergebnis |
| --- | --- |
| Ein CPU-Limit entfällt in Git, ein Speicherlimit wurde nur in Incus gesetzt. | Beide lokalen Overrides entfallen. Von Incus geerbte Werte können weiterhin wirken. |
| Eine bestehende Ressource wird übernommen. | Die Adoption erfordert keine separate manuelle Freigabe. |
| In Git wird aus `plex` die Deklaration `plex-media`. | `plex-media` ist eine neue Instanz. Für `plex` gilt die bisherige Löschrichtlinie. Bei aktivem Pruning und Delete können die Daten der alten Rootdisk verloren gehen. |
| In Incus wird `plex` in `plex-some` umbenannt. Die Tracking-ID bleibt erhalten und der Name `plex` ist frei. | incus-ops benennt dieselbe Instanz wieder in `plex` um. Ihre Daten bleiben erhalten. |
| Eine deklarierte Instanz fehlt, ihre Datenvolumes sind vorhanden. | Die Instanz entsteht erneut mit derselben fachlichen Identität und den vorhandenen Volumes. |
| Ein deklariertes StorageVolume ging verloren. | Es entsteht leer mit derselben fachlichen Identität. Eine Anwendung, die laufen soll, startet wieder. Die verlorenen Daten bleiben verloren. |

### Namenskonflikt nach lokaler Umbenennung

Die als `plex` deklarierte Instanz heißt in Incus jetzt `plex-old` und trägt weiterhin ihre Tracking-ID. Eine neu angelegte Instanz ohne Tracking-ID belegt `plex`. incus-ops meldet den Konflikt, verändert keine der beiden Instanzen und verwaltet unabhängige Ressourcen weiter. Gibt die neue Instanz den Namen frei, benennt incus-ops `plex-old` automatisch wieder in `plex` um.

### Kopie oder Umbenennung

| Beobachtung | Erwartetes Ergebnis |
| --- | --- |
| `plex` und die Kopie `plex-test` tragen dieselbe Tracking-ID. Das Original ist eindeutig erkennbar. | Nur das Original wird als `plex` verwaltet. Die Kopie erhält keine Secret-Berechtigungen des Originals. |
| Das Original entfällt aus Git, Pruning und Delete sind wirksam. | Die Löschfreigabe für das Original gilt ausschließlich für dessen Inkarnation. Die Kopie bleibt erhalten. |
| Nur die erkannte Kopie `plex-test` ist noch vorhanden. Git verlangt `plex`, der Name ist frei und der Verlust des Originals steht fest. | incus-ops erstellt `plex` neu. Es benennt die Kopie nicht um. |
| Zwei Volumes tragen dieselbe Tracking-ID, das Original lässt sich nicht bestimmen. | Die Tracking-ID allein erlaubt weder die Auswahl eines Originals noch die Löschung eines Volumes. |

### Erststart und Wiederanlauf

Git verlangt Running mit aktiviertem autoStart und autoRestart. Eine neu erstellte Instanz steht, eine zweite ist nach einem Absturz gestoppt. Beide sollen laufen, sobald ihre Startvoraussetzungen erfüllt sind. Hat Incus eine Instanz ohne Secret-Bindung bereits wieder gestartet, ist ihr gewünschter Betriebszustand erreicht. Ein Neustart des Reconcilers darf die Wartezeit nach Fehlstarts zurücksetzen.

Nach einem Host-Neustart läuft Incus vor dem Reconciler. Eine Instanz mit Secret-Bindung und denselben Startvorgaben bleibt zunächst gestoppt. Auch der laufende Reconciler allein genügt noch nicht. Sobald der Broker die Freigabe und Verfügbarkeit des benötigten Materials für diese Inkarnation bestätigt hat und die übrigen Startvoraussetzungen erfüllt sind, veranlasst der Reconciler den Start. Endet der Prozess während eines Broker-Ausfalls, gelten beim Wiederanlauf dieselben Voraussetzungen. Siehe [Secret-Bereitstellung](SECRETS.md).

### Ereignis oder dauerhafter Laufwunsch

Bei Unmanaged mit ausschließlich aktiviertem autoRestart bleibt eine manuell gestoppte Instanz nach einem Neustart des Reconcilers stehen. Ein beobachteter Absturz derselben Instanz erlaubt den Wiederanlauf. Bei Running ist diese Unterscheidung unerheblich. Ein Manifest mit Running und deaktiviertem autoRestart ist ungültig. Die zugehörige Instanz bleibt vor Pruning geschützt.

### Anwendung antwortet nicht

Incus meldet Running und sämtliche Sollvorgaben sind erfüllt. Die TCP-Prüfung schlägt fehl. Der Abgleich meldet Konvergenz und die Gesundheitsprüfung eine Störung. Andere Anwendungen erhalten weiterhin ihre Änderungen.

### Rotation während einer Unterbrechung

Der Provider ersetzt Fassung A durch B und anschließend C. Eine gestoppte Instanz bleibt gestoppt und erhält beim nächsten erlaubten Start C. Bei einer laufenden Instanz mit Restart genügt ein belegter Start mit C, auch wenn die Antwort darauf verloren ging. Ein nur vorbereiteter Wert belegt keine Aktivierung. Siehe [Wirksame Konfiguration und Secrets](../adr/043-resource-lifecycle.md#wirksame-konfiguration-und-secrets).

### Neustart nach einem Erstellungsauftrag

Incus akzeptiert den Auftrag, eine Instanz zu erstellen. Vor der Antwort stürzt incus-ops ab. Nach dem Neustart stimmen Tracking-ID, Konfiguration und gewünschter Betriebszustand mit dem aktuellen Soll überein. Die Instanz ist konvergiert. Die fehlende Antwort erfordert weder eine erneute Erstellung noch eine manuelle Bestätigung.

Ist die Instanz beim ersten Abgleich noch nicht sichtbar, kann die Erstellung noch laufen. incus-ops prüft die Lage weiter. Erscheint die Instanz, zählt ihr aktueller Zustand. Steht fest, dass die Erstellung ausgeblieben ist und die Instanz weiterhin fehlt, veranlasst incus-ops die weiterhin gewünschte Erstellung selbstständig. Die verlorene Antwort allein rechtfertigt weder einen zweiten Auftrag noch eine dauerhafte Sperre.

### Unabhängige Konvergenz

Eine gültige Revision ändert zehn voneinander unabhängige Instanzen. Für eine davon ist das Image nicht verfügbar. Die übrigen neun übernehmen ihre Änderungen. Ändert die nächste Revision eine dieser neun Instanzen erneut, übernimmt sie auch diese Änderung, während das Image der zehnten weiterhin fehlt.

Enthält stattdessen das Manifest der zehnten Instanz ein ungültiges Konfigurationsfeld, bleibt ihre Identität aber eindeutig lesbar, übernehmen die neun unabhängigen Instanzen ebenfalls ihre Änderungen. Die zehnte Instanz bleibt auch bei aktivem Pruning und Delete vor einer Löschung aufgrund dieses Fehlers geschützt.

Ist die YAML-Datei so beschädigt, dass die Identität der zehnten Instanz unbekannt bleibt, setzt incus-ops Pruning für alle Ressourcen aus. Die neun gültigen Instanzen übernehmen weiter Änderungen und korrigieren auch manuelle Abweichungen. Nach der Korrektur der Datei bewertet incus-ops das Pruning automatisch anhand des dann aktuellen Sollzustands.

### Entfernen aus Git

Pruning setzt einen erreichbaren Git-Stand mit vollständig bekannten Ressourcenidentitäten voraus. Eine Ressource wird gelöscht, wenn ihre Inkarnation eindeutig dem eigenen Verwaltungsbereich zugeordnet ist, ihre Identität im aktuellen Sollzustand fehlt, die globale Freigabe aktiv ist und die zuletzt erfolgreich angewendete Löschrichtlinie Delete lautet. Standardmäßig ist Pruning aktiv und Delete gilt auch für persistente Volumes. Damit kann das Entfernen einer Deklaration Daten unwiderruflich löschen. Retain erhält die Ressource.

Beispiel für Retain: Ein Volume entfällt in Git und wird anschließend in Incus umbenannt. incus-ops lässt den neuen Namen und die Tracking-ID unangetastet. Sobald Git das Volume im selben Bereich unter dem ursprünglichen Namen wieder deklariert, erkennt incus-ops die eindeutig zugeordnete Inkarnation und stellt den deklarierten Namen wieder her.

Beispiel für einen Ausfall bei aktivem Pruning: Für ein Volume gilt Delete. Während incus-ops ausfällt, wird in Git zuerst Retain gesetzt und dann die Deklaration entfernt. Nach dem Neustart sieht incus-ops den aktuellen Git-Stand und das zugeordnete Volume. Es löscht das Volume, weil Retain nie angewendet wurde.

Ist Pruning beim Entfernen von `plex` pausiert, bleibt die Instanz zunächst bestehen. Kehrt die Deklaration vor dem Ende der Pause zurück, entfällt der Löschgrund. Fehlt sie danach weiterhin, gelten die aktuellen Pruning-Bedingungen. Ein gelöschter oder unlesbarer Quellpfad belegt keinen absichtlich leeren Verwaltungsbereich.

### Git-Ausfall

Git ist unerreichbar, Incus bleibt erreichbar. Der zuletzt bekannte Sollzustand verlangt zwei laufende Instanzen. Eine ist gestoppt, die andere wurde gelöscht. incus-ops startet die erste und erstellt die zweite erneut. Pruning ruht auch dann, wenn der letzte bekannte Stand eine Löschung erlaubte. Sobald Git wieder erreichbar ist, gilt die Pruning-Regel für den aktuellen Stand.

Startet während des Git-Ausfalls der gesamte Host neu, gilt derselbe Sollzustand wie vor dem Neustart. Hat Incus eine Instanz ohne Secret-Bindung bereits gestartet, ist ihr gewünschter Betriebszustand erreicht. Fehlt die zweite Instanz weiterhin, erstellt incus-ops sie ohne erneuten Git-Abruf, sofern die benötigten Images, Secrets und weiteren Abhängigkeiten verfügbar sind. Pruning bleibt pausiert.

### Incus-Ausfall

Ein unerreichbarer Incus-Server belegt keinen Ressourcenverlust. incus-ops ruft weiterhin Änderungen aus Git ab und aktualisiert den Git-Cache unabhängig davon, ob es die Änderungen bereits anwenden kann. Während der Unterbrechung ändert Git eine Instanz, entfernt sie und deklariert sie unter derselben Identität mit neuer Konfiguration erneut. Sobald Incus wieder erreichbar ist, beobachtet incus-ops die vorhandene Instanz und gleicht sie mit der aktuellen Deklaration ab. Die zwischenzeitliche Entfernung löst keine nachträgliche Löschung aus.

### Incus kehrt vor Git zurück

Revision A ist angewendet. Während Incus ausfällt, ermittelt incus-ops Revision B und speichert sie im Git-Cache. B erhöht das CPU-Limit einer Instanz und entfernt die Deklaration eines Volumes. Anschließend fällt Git aus. Sobald Incus zurückkehrt, setzt incus-ops das neue CPU-Limit, obwohl B zuvor nie angewendet wurde. Das Volume bleibt bis zur erneuten Prüfung des aktuellen Git-Stands unangetastet.

Die fachlichen Regeln für [Eindeutigkeit und Pruning](../adr/043-resource-lifecycle.md#eindeutigkeit-und-pruning) gelten nach jeder Unterbrechung erneut. Die technische Zuordnung von StorageVolumes bleibt im Architektur-Review zu prüfen.

**Configuration API:** [Configuration and material delivery](CONFIGURATION-DELIVERY.md) is the implemented authoring contract (#309): `Instance.spec.configurationRefs` is the only application configuration path and the earlier paths are removed. Native ResourceReconciler owns mounts and power; COSI contains no sensitive material. Restart is the default, Live is a per-file or per-tree opt-in. That document also states which parts of its runtime contract are still a target.

The [lifecycle migration preview](LIFECYCLE-MIGRATION.md) compares old and proposed instance policies without advancing the accepted revision.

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

Ablauf: fetch → resolve SHA → immutable Snapshot → strict decode alle Dokumente → statische Schema-/Scope-/Policy-Validierung → globale Referenz-/DAG-Prüfung → Capability-/Ownership-Preflight → transaktional Revision und normalisierte desired specs als aktiv markieren → Runtime publish. Ein ungültiges Dokument macht die Kandidatenrevision ungültig; zuletzt akzeptierter Snapshot bleibt aktiv. Kein partielles Anwenden ungültiger Revisionen; die **Ausführung** gültiger Revisionen ist trotzdem nicht atomar über mehrere Incus-Objekte. Status trennt `fetchedRevision`, `acceptedRevision`, `convergedRevision`. Empty-Snapshot oder unerwartet stark sinkende Ressourcenanzahl explizit blockieren bis genehmigt. Keine Löschung aus fehlgeschlagenem Fetch, Parsing, unbekanntem Kind oder Teillinventar. Bei Git-Ausfall bleibt der letzte bestätigte Snapshot für den Status verfügbar. Native Änderungen warten auf einen frischen Git-Abruf.

### Lokale Prüfung einer Git-Quelle

```sh
incus-ops reconcile validate-git \
  -url https://github.com/example/incus-homelab.git \
  -ref refs/heads/main -path manifests/home -project home \
  -token-file /credentials/git
```

Der Befehl prüft einen Commit ohne Incus-Verbindung. Der integrierte go-git-Client nutzt Git Smart HTTP über TLS, optional mit einem Read-only-Token aus einer Datei und eigener CA. Redirects sind gesperrt. Branch- und Tag-Refs sowie erreichbare SHA-1-Commit-IDs werden unterstützt. Git-Objekte werden für jede neue Revision mit begrenzter Downloadgröße, Objektanzahl und entpackter Größe im Speicher geprüft. Der Decoder liest Ressourcenblobs mit den Endungen `.kyaml`, `.yaml`, `.yml` und `.json` rekursiv aus dem gewählten Verzeichnis und normalisiert ihre YAML- oder JSON-Inhalte vor der strikten Validierung intern nach KYAML. Lokale Validierung und Reconciler nutzen denselben Decoder. Symlinks und Submodule im Manifestbaum führen zur Ablehnung. Ein SSH-Transport bleibt offen.

Im laufenden Reconciler prüft jeder Abruf die Git-Abstammung gegen den aktiven Commit im Journal. Damit kann eine korrigierte Revision vom letzten aktiven Commit ausgehen, wenn eine Kandidatenrevision nach der Manifestprüfung abgelehnt wurde. Eine Änderung der bereits aktivierten Historie bleibt gesperrt.

Die Git-Quelle behält beim wiederholten Polling den zuletzt statisch validierten Satz im Speicher. Ein Fehler oder eine abgelehnte Änderung der Historie erhält die letzte aktive Revision und markiert die Quelle als unverifiziert. `validate-git -accepted-revision` prüft die Abstammung ohne Incus-Verbindung.

Mit der aktiven Revision speichert das Journal die normalisierten Sollressourcen. Nach einem Neustart kann der Reconciler damit den letzten Sollzustand im Status anzeigen. Der Snapshot enthält die Identitätsmetadaten und die deklarierten Secret-Referenzen der Workloads. Native Änderungen und neue Broker-Freigaben verlangen weiterhin einen frisch verifizierten Git-Snapshot. Bestehende Journale übernehmen ihren Snapshot beim nächsten erfolgreichen Abruf. Auch ein unveränderter Commit wird nach dem Neustart erneut geprüft.


### Laufende native Reconciliation

```sh
incus-ops-runtime reconcile run \
  -endpoint https://INCUS_HOST:8443 -project PROJECT -pool POOL \
  -server-cert /credentials/incus-server.crt \
  -client-cert /credentials/incus-client.crt -client-key /credentials/incus-client.key \
  -url https://github.com/example/incus-homelab.git -ref refs/heads/main \
  -token-file /credentials/git -journal /state/operations.db \
  -controller-id 6db5ced9-9b99-4ed1-bcc4-f1a54126dfab
```

Der Reconciler liest Git-Repositories mit go-git über HTTPS. `-initialize-journal` erstellt das Journal beim ersten Start. Folgestarts öffnen die vorhandene Datei. Die Journal-Bindung umfasst die Controller-ID, die Cluster-ID aus dem Serverschlüssel `user.ui.incus-ops.cluster-id` sowie Git-URL, Ref, Pfad und Projekt. Für native Schreiboperationen ist `-apply` erforderlich. `-allow-power` gibt Start und Stop im ausdrücklich abgesicherten Single-Writer-Projekt frei.

Der Prozess veröffentlicht den aktiven Commit und Änderungen am Status als JSON. Ein Ereignis mit `Kind: "coverage"` enthält die Coverage des laufenden Observers im Feld `Coverage`. Eine fehlgeschlagene Repo-Prüfung sperrt Schreibvorgänge, bis eine vollständige Revision wieder frisch verifiziert wurde. Ein Kandidat, der mehr als die Hälfte der bisher akzeptierten nativen Objekte entfernt, wird zurückgewiesen. Bei gewöhnlicher Entfernung protokolliert der Reconciler die Übernahme in den Retain-Status. Mit den in der Hilfe von `reconcile run` beschriebenen Launch-Volumes durchlaufen Workloads mit SecretBinding die [Broker- und Init-Freigabe](SECRETS.md#7-start-update-revoke-reihenfolge). Ohne Launch-Volumes bleiben sie gestoppt.

## 2. COSI Runtime und Resource Graph

COSI State nicht öffentlich exponieren. Namespace `ops` und stabile IDs aus native identity; COSI resources als getypte DTOs, nicht zwangsläufig identisch mit Manifest-Typen. Versionsnummer/ResourceVersion der COSI-Engine ist nicht Git-Generation. `desiredHash` pro Ressource; `revision` global; generation als Journal-Counter nur wenn benötigt. In-Memory State kann bei Start komplett neu befüllt werden. Keine Secret-Werte in COSI.

| Controller | Eingänge | Ausgänge | Ausführungsmodell |
|---|---|---|---|
| GitSource | Bootstrap, Timer | GitRevisionCandidate | Controller (periodischer Trigger) |
| Manifest | Candidate, CapabilitySnapshot | ValidatedRevision, DesiredResourceSet | Controller (ganzer Snapshot) |
| IncusObserverController | REST reads, native lifecycle WebSocket events, resync timer | ObservedInstance/Volume/Profile/Network, Coverage | Mandatory dedicated Controller (full + targeted) |
| DependencyPlanner | AcceptedRevision, observed, inventory | ResourceIntent / DAG readiness | Controller (globaler Plan) |
| Binding | BindingSpec + InstanceIntent | BindingState, LaunchContractRef | QController je Binding; Broker-ACK |
| ResourceReconciler | ResourceIntent, observed, dependency, BindingState | AppliedResource, ActionStatus | QController je native key |
| Status | Intent, AppliedResource, SourceStatus, coverage | ResourceStatus / Summary | Controller, read-only |

Output Ownership je Typ exklusiv, keine zwei Controller schreiben dieselbe Statusressource. Mapped Inputs für Observer-/Binding-/Dependency-Events; QController-Key = native identity, Queue concurrency zwei; externer Lock pro Key inkl. Rebuild und Delete. COSI QController bietet InputQPrimary/InputQMapped und per-item Retry; Source/Observer verwenden externe Trigger im normalen Controller. `StartTrackingOutputs`/`CleanupOutputs` nur für abgeleitete Ressourcen ohne Finalizer, niemals Incus-Löschsemantik daran koppeln. Finalizer für Bindings/managed Teardown im RAM, zusätzlich persistierte Journal-Phasen, da RAM-Finalizer bei Crash verschwinden. Journal ist Authority für externe Side Effects; COSI ist Scheduling/Dependency Engine. Kein Fake von Kubernetes `ownerReferences` oder server-side apply.

Atomic snapshot publication: erst alle DesiredResources unter Kandidatenrevision erstellen, dann `ActiveRevision` Pointer umschalten; alte Outputs erst nach Pointerwechsel entfernen. Controller liest Snapshot immer konsistent anhand Revision-ID; superseded intent vor jedem API-Write neu prüfen; laufende Operation nicht blind abbrechen, anschließend reobserve. Abhängigkeiten über explizites dependsOn plus native Profile/Volume/Network refs und Binding. Zyklus als Validierungsfehler mit Pfad. Fehlende externe Dependency blockiert nur abhängiges Objekt, nicht unabhängige Ressourcen. `Ready` bedeutet infra-konvergiert (Incus Running wenn verlangt, Broker ACK), nicht HTTP-App-Gesundheit. Keine readiness polling DSL im MVP; optional native/extern überwachte Checks später.

## 3. IncusObserverController

**Verbindliche Architektur (ADR-004):** Ein dedizierter, lesender COSI-Controller innerhalb von `incus-ops reconcile` konsumiert native Incus-Lifecycle-Events über den authentifizierten WebSocket `/1.0/events` des offiziellen Incus Go Clients. Er ist alleiniger Writer der typisierten `ObservedInstance`, `ObservedVolume`, `ObservedProfile`, `ObservedNetwork` und `Coverage`-Ressourcen. Keine zusätzliche Binary-Rolle, kein externer Dienst, kein reiner Polling-Observer. Beobachtung im MVP umfasst Instanzen und Custom Volumes sowie externe Profile/Networks, soweit für die Auflösung von Abhängigkeiten erforderlich.

```text
Incus lifecycle WebSocket -> coalesced invalidation (native identity)
                          -> authoritative REST GET/List
                          -> typed COSI ObservedResource + Coverage
                          -> mapped QController input
                          -> idempotent native reconciliation
```

- **Bootstrap:** Subscribe vor der ersten vollständigen Inventur. Scope pro Projekt/Kind erfassen, Events während der Inventur als bounded dirty-key set sammeln und danach erneut lesen. Unbekannte oder nicht eindeutig einem Key zuordenbare Events invalidieren den betroffenen Scope und veranlassen einen Relist. Rename invalidiert alte und neue Identität, bei unklarer Zuordnung den gesamten Scope. Coverage erst nach erfolgreicher Inventur und Verarbeitung der währenddessen erkannten Invalidierungen als vollständig markieren. Dies ist eventual consistency, keine transaktionale Incus-Snapshot-Garantie.
- **Steady state:** Ereignisse sind ausschließlich Invalidierungen, niemals vollständiger Live State. Native Identität umfasst Project, Kind und Name sowie Pool und weitere native Scope-Felder, soweit erforderlich. Deduplication/Coalescing, begrenzte Queue und begrenzte parallele Reads. GET/List liefert den autoritativen Zustand; publiziere nur semantisch geänderte Observed Resources (volatile Felder nicht als Desired Drift behandeln). COSI mapped inputs triggern die betroffenen ResourceReconciler-QController. Eigene Writes erzeugen ebenfalls Events und müssen nach frischem Vergleich zum No-op konvergieren. Kein permanentes Vollpolling; vollständiger periodischer Resync (Default 5 min) bleibt verpflichtendes Sicherheitsnetz.
- **Fehler und Wiederanlauf:** Disconnect, Overflow oder unsichere Coverage sofort als Unknown markieren; Mutationen im betroffenen Scope bis zum erfolgreichen vollständigen Resync sperren. Alte Observations dürfen als stale diagnostisch erhalten bleiben, gelten aber nicht als aktueller Beweis von Existenz oder Abwesenheit. Reconnect mit bounded exponential backoff und jitter; keine Replay-Garantie voraussetzen. Bei Reconnect erneut subscribe, vollständig lesen und gepufferte Invalidierungen abarbeiten. Ein 403, Timeout, 5xx oder Teillist ist kein Abwesenheitsbeweis; nur erfolgreiche autorisierte 404 bzw. vollständige autorisierte Inventur darf Abwesenheit feststellen. Nie aus Event-Action allein löschen. GET/ETag vor Mutation bleibt unabhängig vom Observer-Cache verpflichtend.

  Eine vollständige native Liste enthält ein JSON-Array in `metadata`. Ein leerer Bestand wird durch `[]` bestätigt. Bei `null` oder einem ungültigen Listeneintrag behält der Observer die bisherigen Beobachtungen und markiert die Coverage als Unknown.
- **Lifecycle/Status:** Context cancellation beendet Listener, Queue und laufende Reads. Exponiere Verbindungsgesundheit, Zeitpunkt der letzten vollständigen Inventur je Scope, Resync-/Fehler-/Overflow-Zähler und stale/unknown Coverage ohne Secret-Werte oder unbeschränkt kardinale Labels. Ein stiller Stream allein beweist weder einen Fehler noch Vollständigkeit; periodische Inventur bleibt notwendig.
- **Verifikationsgrenze:** Event-Scope, Projektfilter, Berechtigungen und tatsächliche Event-Arten der gepinnten Incus-Version müssen auf einer disposable Incus-Installation belegt werden. Eine API-Erweiterung oder ein fehlendes Event darf nicht durch unsichere Annahmen kaschiert werden. COSI State bleibt rekonstruierbar im RAM; der Observer persistiert keine Secret-Werte und übernimmt keine Mutation oder externe Ownership.

Der Observer beobachtet ein Projekt auf einem eigenständigen Incus-Server. Er führt Coverage je Ressourcentyp und bei Custom Volumes je ausgewähltem Pool. Geerbte Profile, Netze und Volumes sowie aus `default` freigegebene Netze bleiben `Unknown`, solange ihr effektives Projekt über den Stream des gewählten Projekts nicht beobachtet werden kann. Bei einer mehrdeutigen Invalidierung erneuert der Observer die Inventur des Projekts. Die Observations enthalten native Identitäten, Zustandsmerkmale und einen Digest der relevanten Felder. Für die Feld-Ownership und für Schreiboperationen ist weiterhin ein frischer Incus-GET erforderlich.

### Beobachtung von Laufzeitadressen

`ObservedInstance.Network` enthält eine begrenzte Projektion der effektiven NICs aus `ExpandedDevices` und der Gastinterfaces aus `GET /1.0/instances/<name>/state`. Die Zuordnung verlangt einen expliziten Interfacenamen oder eine eindeutige native MAC-Adresse. Die Projektauflösung berücksichtigt geerbte Netze und aus `default` freigegebene Netze. Angeforderte statische Adressen, DHCP-Reservierungen und Geräte-Keys gelten nicht als Laufzeitbeleg. Der Konfigurationsdigest enthält keine Laufzeitadressen.

Ein separater, abbrechbarer Worker aktualisiert laufende Instanzen standardmäßig im Minutenintervall. Er führt höchstens einen nativen Laufzeit-Read gleichzeitig aus. Lifecycle-Invalidierungen verwerfen ausstehende Resultate. Eine fehlende oder fehlerhafte Laufzeitantwort macht nur die Netzwerkprojektion unbekannt. Verbraucher benötigen vollständige, verbundene Instanz-Coverage und eine bekannte Projektion mit eindeutiger Zuordnung. Ohne erneuten erfolgreichen Read verfällt die Projektion spätestens nach zwei Intervallen unter normaler Verarbeitung. Profil- oder Netzereignisse außerhalb des Projekt-Streams können erst beim periodischen Read sichtbar werden. Erreichbarkeit und ein transaktionaler Snapshot über API-Endpunkte sind nicht garantiert.

## 4. Ownership und Drift

MVP: **field-scoped three-way merge** für native `config`, `devices` und optionale skalare/Listenfelder; kein Anspruch auf Kubernetes SSA-Konfliktsemantik. Native API liefert häufig vollständige Put-Struktur, also aus `Writable()`/frischem GET bilden, explizite managed Werte überschreiben, ungeowned erhalten, imperative Update-Felder stets leeren/auslassen. Config-Ownership pro Key; Device-Ownership zunächst pro Device-Name als atomare Map (nicht pro Option); Profiles-Liste atomar und geordnet; explizit leere Liste unterscheidet sich von abwesend. Vergleiche lokale Config/Devices, nicht expanded config; native Profile-Defaults und `volatile.*`, `image.*`, server-generated MAC usw. aus Desired-Projektion ausfiltern. Device mit geerbtem Namen kann native Overrides auslösen; Profile-Konflikte vor Apply erkennen; Profile-Removal nicht als lokale Device-Löschung interpretieren.

| desired D | last applied A | live L | Aktion |
|---|---|---|---|
| Key vorhanden, L gleich D | beliebig | gleich | no-op, Ownership nur bei bestätigter Übernahme |
| Key vorhanden, L ungleich D | owned | abweichend | Drift reparieren, sofern Policy erlaubt |
| Key neu in D | unowned | abweichend | Konflikt; nur explizites claim/adopt erlaubt |
| Key nicht mehr in D | owned | beliebig | Key entfernen, soweit sicher; Journal-Ownership danach entfernen |
| Key nicht in D | unowned | beliebig | erhalten |

Bei Incus-Ops-eigenen Instanzen sind `limits.cpu`, `limits.memory`, `boot.autostart`, `boot.autostart.priority`, `boot.autostart.delay`, `boot.autorestart` und `security.protection.delete` auch ohne früheren Eintrag im Journal verwaltet. Fehlt der Key im Git-Soll, wird der lokale Override entfernt. Die Boot-Keys leitet das Manifest aus `powerState`, Rolle und Binding ab ([ADR-037](../adr/037-power-policy-host-start.md)); ein abweichender Live-Wert ist Drift. Geerbte Profilwerte und native Defaults bleiben wirksam. OCI-Image-Defaults (`oci.*`) und `security.secureboot` bleiben auf dem deklarierten Ownership-Pfad, weil Live-Updates dort nicht sicher sind. Für laufende Management-Container gilt derselbe Vergleich. Reine Plan-/OpenTofu-Vorschauen teilen dieselben Diff-Regeln: eine Entfernung nennt Feld, beobachteten Wert und leeres Soll. Der Reconciler prüft Ownership, Management-Identität, aktuelle Revision und Beobachtungsabdeckung vor dem bedingten Update.

Serverseitige Normalisierung (units, leere Maps, defaults, booleans in Stringmaps) adapter-spezifisch; Hash über gewünschte Projektion plus erwartete normalisierte Managed Projection; wenn API den Wert nach Write normalisiert und nicht äquivalent erkennbar ist, blockieren nach begrenztem Retry statt permanenter Schreibschleife. Fehlende native Config-Keys im GET können effektive Defaults bedeuten; lokale explizite Ownership muss dennoch konsistent bleiben. Security-sensitive/native Escape-Hatch-Keys siehe Secrets/Operations.

Ownership marker in `user.incus-ops.owner`, `.source`, `.resource-id`, `.desired-hash` (wo native `user.*` unterstützt; pro Kind prüfen). Keine Secret-Werte. Bei Objekten ohne markerfähige Config nur Journal-Ownership und explizite UID/Fingerprint-Bindung; kein automatisches Pruning. Ressourcen-ID zufällig generiert, unabhängig vom Namen, in Journal und API marker (keine Wiederverwendung bei neuem Create). Marker dienen Crash-Recovery, nicht als Trust Boundary gegen Admin. Ein existierendes unmarkiertes Objekt wird nie automatisch adoptiert. Unbekannter Marker oder fremde Owner-ID = Conflict. Manuelles Löschen und neu Erstellen unter gleichem Namen erzeugt ein neues unowned Objekt und wird nicht überschrieben; wenn Objekt fehlt, Wiederherstellung nur gemäß Lifecycle-Policy (persistente Rootdisk/Volume nicht als leere Ersatzinstanz erzeugen).

Für eine bestehende persistente Instanz oder ein Custom Filesystem Volume den einzigen Reconciler mit `reconcile run --plan-adoption` und seinen normalen Projekt-, TLS-, Git- und Journal-Optionen starten. Der Status `adoption_approval_required` zeigt Ressourcen-ID im GitOps-Namensraum, akzeptierten Commit und `AdoptionApproval`. Nach Prüfung des Manifests denselben Reconciler mit `--approve-adoption <AdoptionApproval>` starten. Beide Modi laufen bei pausiertem regulärem Apply. Der Digest bindet Controller, Server, Git-Quelle, Commit, Ziel, Erstellungszeit, ETag und die geplante Ownership. Eine veränderte Vorbedingung verlangt einen neuen Plan.

Ein neues Journal rekonstruiert Ownership nicht aus Markern. Die Journal-Recovery (#324) klassifiziert markierte Live-Instanzen und Custom-Volumes gegen eine verifizierte Git-Revision: `recoverable`, `drifted`, `missing`, `foreign`, `malformed`, `duplicate_resource_id`, `unsupported` und `unmarked`. `desired-hash` belegt nur den früheren Sollzustand; Feld-Ownership stammt aus den Git-Feldern und der Live-Projektion.

Für die genehmigte Wiederherstellung den einzigen Reconciler mit `reconcile run --plan-journal-recovery` und denselben Projekt-, TLS-, Git- und Journal-Optionen starten. Reguläres `--apply` bleibt pausiert; Adoption und Journal-Recovery schließen sich gegenseitig aus. Der Status `journal_recovery_approval_required` zeigt `JournalRecoveryApproval` und die Anzahl `JournalRecoverable`. Nach Prüfung denselben Reconciler mit `--approve-journal-recovery <JournalRecoveryApproval>` starten. Vor jedem Journal-Schreiben prüft der Reconciler die Plan-Vorbedingungen erneut gegen Live-Marker; ein abweichender Digest, Drift oder doppelte Resource-IDs verwerfen den Write. Die Wiederherstellung schreibt nur Journal-`Applied`-Einträge mit den ursprünglichen Marker-Resource-IDs und den geplanten `OwnedFields` — Workloads und Volumes bleiben unverändert. Prune bleibt während der Recovery deaktiviert; fehlende Git-Ressourcen erzeugen keine Prune-Intents. Broker-Policy, Epoch und Revocation werden nicht aus Markern abgeleitet.

Die Übernahme setzt nur die Ownership-Marker über den nativen bedingten Update-Aufruf und speichert die im Manifest benannten Feldpfade mit einem Digest der beobachteten Werte. Instanzkonfiguration, Geräte, Volumedaten und Power bleiben dabei erhalten. Für manuell importierte Roots `incus.source` auslassen. Eine angegebene lokale Image-Quelle muss mit dem nativen Basis-Fingerprint übereinstimmen. Gebundene OCI-Instanzen müssen gestoppt sein, mit deaktiviertem Autostart und gelösten Secret-Mounts. Erst der reguläre Reconciler übernimmt weitere Änderungen und die Broker-Freigabe.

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


Der native Writer verlangt für Konfigurations- und Volume-Updates den aktuellen ETag. Eine bestätigte Ablehnung mit HTTP 412 erlaubt eine Neuplanung. Bei einer verlorenen Antwort bleibt der Intent bestehen, bis eine native Operation und ein frischer GET die Postcondition bestätigen oder der GET nach Ablauf der Operationsdaten die exakte Postcondition belegt. Für Start und Stop auf Incus 7.7 gilt eine ausdrückliche Single-Writer-Freigabe mit einem frischen Abgleich der nativen Identität und der Power-State-Vorbedingung. Ephemere Instanzen sind von diesem Pfad ausgeschlossen.

Bei Custom Volumes unter Incus 7.7 deckt der native ETag Name, Typ und Konfiguration ab. Der letzte native GET prüft zusätzlich die Beschreibung. Weicht sie vom Plan ab, verwirft der Reconciler den Intent vor dem PUT und plant erneut. Änderungen an Volume-Beschreibungen durch andere Writer erfordern einen pausierten Reconciler, da der Server diese Änderungen zwischen dem letzten GET und dem PUT nicht über `If-Match` abgleicht.

Der Journal-Eintrag einer Instanz bindet die gewählte Image-Quelle an die Ownership. Ein geänderter Image-Digest verlangt eine Lifecycle-Operation. Der native Pfad für Create, Update und Power lässt Rootdisk und persistente Volumes bestehen. Änderungen der Volume-Größe erfordern eine belegte bisherige Größe und erlauben nur die Erweiterung.

## 6. Image- und Power-Lifecycle

In einem Projekt mit eigenem Image-Speicher importiert Incus den gepinnten OCI-Digest vor dem Create-Intent. Der Reconciler prüft den nativen Fingerprint und erstellt die Instanz daraus. Bereits vorhandene Image-Einträge verwendet er unter ihrem exakten Fingerprint, ohne deren Freigabe- oder Update-Einstellungen zu ändern. Ein fehlgeschlagener Import liefert `image_import_unavailable` und lässt eine korrigierte Git-Revision erneut planen. Für Projekte mit geerbten Images bleibt der native Pull beim Erstellen erhalten. Dort prüft Incus die Berechtigung am effektiven Image-Projekt anders als beim separaten Import.

Git enthält gewünschte immutable OCI image digest; Renovate oder CI aktualisiert Referenz. Tag-only im Dev zulässig, im MVP keine periodische Tag-Überwachung: Image-Version folgt Git, nicht Registry Drift; native Incus Image Cache/Auto-Update nicht als Workload-Rollout interpretieren. Resolve platform digest und nativen image fingerprint, persist mapping; Registry auth ausschließlich Reconciler-/Incus-seitig, kein Secret in API Source-URL oder Manifest. Private Registry-Pull als separater PoC; initial public images. Bei Image-Wechsel gilt:

1. `Manual` oder persistent root: report `ImageUpdatePending`, keine Rootdisk-Änderung. HAOS Guest-Updates nicht gegen ursprüngliches Image zurückrollen.
2. `RecreateRoot` + `Disposable` OCI: vorab neues Image importieren, native Fähigkeit/Format prüfen, LaunchContract vorbereiten, sicherstellen dass notwendige Nutzdaten auf expliziten Custom Volumes liegen und keine Snapshots existieren (Incus Rebuild kann Snapshots nicht erhalten). Backup/rollback policy im Plan vermerken; stoppen, rebuild via native API nur auf bestätigtem Weg, neue native Metadaten auslesen, neue Wrapper-/Binding-Konfiguration verifizieren, starten. Rebuild wipe ist bewusst opt-in, kein Workload-Rollout ohne Downtime versprechen. Keine Default-DELETE+CREATE-Kette, falls Rebuild nicht unterstützt. Marker und Custom Volume Attachments erhalten/verifizieren; bei ungeklärter Operation blockieren. Keine zwei gleichzeitig laufenden Instanzen auf demselben schreibbaren Datenvolume.
3. Falls App nicht startet: Status Failed, kein endloser Neu-Rebuild. Rückkehr zu vorherigem Digest nur durch Git-Revert, das wieder Rootdisk ersetzt; Datenbankschemata werden dadurch nicht zurückgerollt. Stateful App muss vor Update eigenes kompatibles Backup haben.

Für `RecreateRoot` muss `allowRestart` explizit `true` sein. Ohne Freigabe importiert der Reconciler lediglich das gepinnte Image in das private Projekt und gibt den Status `image_update_pending` mit `RebuildApproval`, `RebuildFrom` und `RebuildTo` aus. Der laufende Prozess bleibt dabei bestehen. Die Fingerprints im Status sind native Incus-Fingerprints. Nach Prüfung des privaten Git-Commits und der Backup-Lage trägt der Betreiber den exakten Digest mit `--approve-rebuild` in den Start des Reconcilers ein. `--apply` und `--allow-power` müssen gesetzt sein. Der Digest bindet den Commit, die Instanzinkarnation, die stabile native Konfiguration und den erwarteten Zustand nach dem Ersatz. Eine neue Revision oder eine relevante native Änderung erfordert eine neue Freigabe.

Der Reconciler verlangt `instances_rebuild`, ein lokales OCI-Ziel-Image der passenden Architektur, wirksam deaktivierten Autostart und ein Snapshot-freies Root-Volume. Nach der Freigabe schaltet er den abgeleiteten Autostart über das Journal ab; der Update-Pfad stellt ihn nach dem Ersatz wieder her. Prune schaltet ihn vor dem Stopp ebenso ab. Boot-Keys gehören nicht zum freigegebenen Rebuild-Gegenstand. Eingebundene Datenvolumes müssen als native Custom Volumes explizit deklariert sein. Nach einer freigegebenen Aktion prüft der Reconciler den gestoppten Zustand, den neuen Image-Fingerprint und die erhaltenen Mounts und Konfigurationen. Bei unklarer nativer Antwort erfolgt die Verifikation aus dem Journal. Ein bekannter unsicherer Ausgang bleibt zur Wiederherstellung gesperrt.

Hot-update-fähige Felder mit dokumentierter Capability-Liste anwenden; für Cold-Changes geplanten Stop/Update/Start nur bei expliziter `allowRestart` (Default false für VM/Persistent, true für disposable OCI als Vorschlag). Kein automatischer Restart bei unklarer Live-Update-Fähigkeit. Start erst wenn Binding-Policy ACK und Contract installiert. Manual `incus start` kann Broker nicht umgehen, weil init im tatsächlichen OCI entrypoint; Admin kann das natürlich ändern und ist trusted. Event-only kann kurzzeitige Drift nicht verhindern (keine Admission). Für GitOps-only power state kein hektisches Re-Start bei fehlendem Broker; feste retry budgets und readiness conditions. `Running` prüft Incus state, nicht App readiness.

Bei Start und Stop eines Containers prüft die Journal-Recovery den Ownership-Marker, den Power-Zustand und die übrige verwaltete Konfiguration. Gleichzeitige Änderungen an den immer verwalteten Config-Overrides werden anschließend per bedingtem Update korrigiert. Ältere offene Power-Intents behalten ihre vollständige Postcondition. Vor einem Downgrade offene Operationen abarbeiten.

### Deklarativer Image-Import

Der Reconciler bereitet eine deklarierte [Inline-Quelle](MANIFESTS.md#inline-image-quellen) bei Bedarf für eine zulässige Erstanlage oder einen freigegebenen OCI-Root-Ersatz vor. Er prüft vorher die aktive Git-Revision, den nativen Zieltyp, die Architektur, Projekt- und Storage-Fähigkeiten sowie Ownership und Live-Zustand. Für eine persistente VM ist der Import an eine frische, autoritativ bestätigte Erstanlage gebunden. Eine fremde VM oder ein ungeklärter früherer Create blockiert diese.

1. **Import identifizieren.** Der Reconciler journalisiert den Import-Intent vor nativen Änderungen. Die Importidentität umfasst Server, effektives Image-Projekt, Architektur, Quelltyp, kanonische Quellidentität und Quell-Digest. Gleichzeitige autorisierte Referenzen teilen sich den Import. Einen bereits bestätigten Fingerprint verwendet der Reconciler nach aktueller Prüfung im Zielprojekt erneut. Der Zugang zur Registry gehört zur Autorisierung, die Rotation des Tokens ändert die Image-Identität nicht.
2. **OCI vorbereiten.** Für öffentliche OCI-Images kann der Reconciler den bestehenden nativen Pull mit Digest verwenden. Für private OCI-Images prüft er `features.images=true` und die Zugehörigkeit des nativen Image-Speichers zum Manifestprojekt. Ein aus `default` geerbter Image-Speicher blockiert den privaten Import. Jeder erforderliche Pull verlangt einen Grant für die aktuelle Instanz, Registry, Repository und den gepinnten Digest. Der Reconciler löst die Zugangsdaten dafür in seiner privaten Material-Authority auf und prüft das passende Plattform-Manifest. Der OCI-Worker konvertiert das geprüfte Layout ohne Netzwerkzugriff. [Registry-Auth-Vertrag](SECRETS.md#registry-auth-für-image-import)
3. **QCOW2 vorbereiten.** Ein unprivilegierter, kurzlebiger OCI-Worker aus der gepinnten Release-Distribution lädt ausschließlich von erlaubten HTTPS-Ursprüngen. Er prüft Weiterleitungen, Zeit- und Größenlimits sowie SHA-256 vor der Dekompression. Danach prüft er Format und virtuelle Größe und weist externe Backing- und Datendateien ab. Er stellt ein natives Incus-VM-Image mit deterministischen Metadaten im eigenen temporären Volume bereit. `qemu-img` kann die Disk prüfen und bei Bedarf konvertieren. Eine eigenständige QCOW2 kann der Worker als `rootfs.img` übernehmen. [Native Incus-Imageformate](https://linuxcontainers.org/incus/docs/main/reference/image_format/)
4. **Prüfen und übernehmen.** Der Reconciler liest ein Worker-Ergebnis erst nach erfolgreichem Ende aus dem schreibgeschützten Staging-Volume. Er prüft das Artefakt, führt den nativen Import aus und bestätigt Typ, Architektur, Fingerprint und Projektsichtbarkeit. Ein privat bezogenes Image bleibt im Zielprojekt privat und wird ohne native Auto-Updates importiert. Vor Create oder Rebuild prüft er die aktive Revision, Autorisierung und die nativen Vorbedingungen erneut. Der Reconciler bleibt alleiniger Writer für Image und Instanz.
5. **Wiederanlauf und Fehler.** Nach Timeout oder Neustart prüft der Reconciler zuerst Operation, Fingerprint und Intent. Uneindeutiger Zustand ergibt `RecoveryRequired`. Der Reconciler räumt nach Abschluss oder Abbruch die bestätigten eigenen Worker und Staging-Artefakte auf. Auth-, Digest- und Downloadfehler blockieren nur abhängige Operationen. Die Fehlermeldung enthält eine Kategorie und den betroffenen Ressourcennamen. Laufende Instanzen behalten ihren Zustand. Beim Entfernen einer Inline-Quelle bleiben bereits importierte Images und vorhandene Rootdisks erhalten.

Der Reconciler startet einen unprivilegierten OCI-Worker aus einem lokal vorliegenden, gepinnten Release-Image. Der Worker erhält seinen eigenen temporären Root-Datenträger und ausschließlich ein vom Betreiber ausgewähltes verwaltetes Egress-Netz. Er erbt keine Profile, erhält keine Zugangsdaten und verwendet keinen Guest API Socket. `prepare-disk` prüft die erlaubten HTTPS-Ursprünge, den Download-Digest und den Header der entpackten Disk. Es veröffentlicht `metadata.tar.gz` und `rootfs.img` zusammen per Verzeichnis-Rename. Der Reconciler liest die Dateien erst aus dem gestoppten Worker und kontrolliert Eigentümer, Modus und Größe.

Der Reconciler berechnet den nativen Fingerprint aus Metadaten und Disk und speichert ihn vor dem Upload. Nach einem Abbruch prüft er den Fingerprint im Zielprojekt und, sofern gespeichert, die Incus-Operations-ID. Erst der bestätigte Fingerprint gibt die journalisierte VM-Erstanlage frei. Konfiguriert wird der Worker am Reconciler mit `--disk-worker-fingerprint`, `--disk-worker-pool`, `--disk-worker-network` und mindestens einem `--disk-allowed-origin`.

Die Laufzeitabnahme umfasst einen privaten OCI-Pull und erneuten Abruf nach Credential-Rotation, eine Ablehnung außerhalb von Registry-/Repository-Scope und einen QCOW2-Import mit anschließendem VM-Boot. Je ein Neustart während Import und Erstanlage muss den vorhandenen Intent wieder aufnehmen. Ein geänderter QCOW2-Digest an einer laufenden VM meldet `ImageUpdatePending`; ihre Rootdisk bleibt erhalten.

## 7. Pruning und Removal

Legacy revisions default to Retain. IncusOps v1alpha3 enables pruning by default and accepts an explicit `prune: false` pause. Only an instance that previously opted into v1alpha3 with effective Delete can be pruned. Bei Entfernen eines Manifests bleibt Objekt mit `Orphaned/Retained` im Journal und in Incus, solange nicht explizites Delete opt-in UND global prune ON UND erfolgreich validierter frischer Git-Snapshot UND vollständige Inventory Coverage. Das Journal bindet die akzeptierte Entfernung an Marker und native UUID. v1alpha3 verwendet den akzeptierten Git-Commit als Autorisierung. Keine Prune aus Revisionswechsel mitten in laufender Operation, nie aus COSI Cleanup. VM/Volume/Pool/Project und Managementinstanzen grundsätzlich geschützt. Dependency-Reverse-Order (Instance stop/delete vor Volume, letzteres immer retain), UsedBy-Prüfung; Fremdabhängigkeiten blockieren. Binding-Removal als eigene Security-Operation: sofortige Revocation vor Weiterbetrieb bzw. Stop; kein automatisches Wiederaktivieren aus alter Policy. Retained Workload mit SecretBinding benötigt explizit entschiedenen Weiterbetrieb: nach Entnahme aus Git standardmäßig stoppen/revoke statt unverwaltet Secrets weiter ausliefern; laufende Secrets können nicht zurückgerufen werden. Bei Retain ohne Binding keine Stop-Aktion. Löschschutz `security.protection.delete` nicht automatisch abschalten.

## 8. Status

Wenn die Verifikation eines ausstehenden Vorgangs an nativen Daten scheitert, enthält der JSON-Aktionsstatus zusätzlich `Recovery`. `Action`, `Phase`, `Intent` und `Revision` stammen aus dem Journal. Die Revision des Intents kann von der aktiven Git-Revision im äußeren Status abweichen. Wenn Incus eine Vorgangs-ID mitgeteilt hat, kann der Betreiber sie mit `Recovery.Operation` in der nativen API nachschlagen. `Recovery.Reason` unterscheidet einen fehlgeschlagenen oder derzeit nicht abfragbaren Incus-Vorgang von einem fehlgeschlagenen Instanz- oder Volume-Read, einer fehlenden Ressource sowie einer abweichenden Identität oder Postcondition. Der Status enthält keine nativen Fehlermeldungen, Nutzdaten oder Zugangsdaten. Die Diagnose gibt keine Mutation frei.

Conditions: `Accepted`, `DependenciesReady`, `SecretsReady`, `Applied`, `Ready`, `Degraded`, `Drifted`, `PrunePending`, `RecoveryRequired`; Type/Status True|False|Unknown, stable reason code, bounded sanitized message, lastTransitionTime bei tatsächlicher Statusänderung, observedRevision/hash. Global summary listet Fetch/Accept/Converge, coverage, queue/backoff, management version. Die CLI liest den atomar exportierten Status aus dem Reconciler-Volume. Der CI-Runner erhält ausschließlich das schreibgeschützte Status-Unterverzeichnis und separate Incus-Leserechte für die unabhängige Prüfung der laufenden Management-Rollen. Details und Exit-Codes stehen unter [Read-only deployment status](OPERATIONS.md#read-only-deployment-status). Prometheus-compatible metrics required for observability integration (ADR-017), initially reconcile duration, operation count/error, source age, blocked count, broker request latency/error, keine secrets/hochkardinalen IDs in labels.

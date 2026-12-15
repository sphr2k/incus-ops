# Architektur-Review der Reconciliation

Review vom 13. Dezember 2026 für [ADR-043](../adr/043-resource-lifecycle.md) und die [Betriebsfälle](RECONCILIATION.md#fachliches-zielmodell). Geprüft wurde der Quellstand `6dd5bbb9` einschließlich der relevanten Änderungen bis `22ddecd3` auf main. Die Empfehlungen beschreiben ein Zielbild. Es gab keinen Laufzeittest.

## Urteil

Der Reconciler sollte für jede betroffene Identität dieselbe Entscheidung treffen können, egal ob Git, ein Incus-Ereignis, ein Timer oder ein Prozessneustart den Abgleich ausgelöst hat. Der heutige Entwurf verlangt dafür Kenntnisse früherer Aufträge in der Queue, im Writer und in der Statusausgabe. Das Journal nur durch eine andere Datenbank oder durch Marker für Operationsphasen zu ersetzen würde diese Kopplung erhalten.

Empfehlung: Sollstand und beobachtete Zuordnung unabhängig ermitteln. Eine einzige Stelle entscheidet pro Ressource über den nächsten zulässigen Schritt. Nach einer Änderung zählt die erneute Beobachtung. COSI kann die Ausführung und erneute Zustellung weiter übernehmen. Die drei Rollen und der einzelne Writer bleiben bestehen. Die gegebenenfalls nötigen Nachweise für einzelne Wirkungen bleiben beim verantwortlichen Modul.

## Vergleich der Entwürfe

| Entwurf | Wo wird entschieden? | Verhalten nach einem Abbruch | Bewertung |
| --- | --- | --- | --- |
| Bestehende Journalaufrufe hinter einem kleineren Interface | Weiter in Queue, Writer und Status | Wiederaufnahme über die bisherige Phase | Wenig Änderung, aber dieselbe Abhängigkeit von der Vorgeschichte. |
| Vollständiger Plan für eine Git-Revision | Zentral vor der Ausführung | Der Plan muss vor jeder Wirkung neu validiert werden | Gut für eine Vorschau. Als Ablaufsteuerung bei parallel wechselndem Ist und Soll zu schnell veraltet. |
| Ein Abgleich je Identität | Im Ressourcenabgleich anhand aktueller Fakten | Derselbe Einstieg wie bei normalen Änderungen | Beste Übereinstimmung mit unabhängiger Konvergenz. Erfordert eine verlässliche Beobachtung des relevanten Bereichs. |

Die dritte Variante vermeidet einen eigenen Ausführungspfad für Recovery. Die Vorschau darf dieselbe Entscheidung ohne Mutation verwenden. Eine später ausgeführte Änderung erfordert eine erneute Bewertung.

## Befunde nach Auswirkung

### 1. Der Git-Cache hängt an der Erreichbarkeit von Incus

[Runtime.setup](../../projects/incus-ops/internal/engine/runtime.go) verbindet Incus und öffnet das gebundene Journal vor dem Aufbau der Git-Quelle. Auch die Bindung an die Cluster-ID in [#485](https://github.com/sphr2k/incus-ops/pull/485) ändert diese Reihenfolge nicht. Bei einem Kaltstart ohne Incus kann daher kein neuer Git-Stand verfügbar werden. Im laufenden Prozess hängt die Annahme eines Kandidaten unter anderem an der Prüfung von Ingress-Netzen in [sourceController.accept](../../projects/incus-ops/internal/engine/source.go).

Umgekehrt beenden [handleNode](../../projects/incus-ops/internal/engine/handlers.go) und [authorize](../../projects/incus-ops/internal/engine/queue.go) bei fehlender Git-Frische den normalen Abgleich. Ein erfolgreich geladener Cache allein hilft dann nicht. Auch [healthController.sample](../../projects/incus-ops/internal/engine/health.go) koppelt die Beobachtung an die Git-Frische.

**Konsequenz.** Das Lesen und dauerhafte Ablegen eines Git-Stands braucht keine Incus-Verbindung. Die Bindung an das richtige Deployment und den richtigen Cluster bleibt Voraussetzung für Wirkungen. Eine ungültige Zuordnung des Ziels sperrt den Zugriff auf dieses Ziel. Eine unerreichbare Git-Quelle sperrt Pruning. Die Prüfung eines benötigten Netzes betrifft dessen Verbraucher. Diese drei Entscheidungen dürfen nicht in einem gemeinsamen Wahrheitswert verschwinden.

### 2. Fehlerisolation scheitert bereits vor der Queue

[Source.candidate](../../projects/incus-ops/internal/gitsource/source.go) rendert und dekodiert den ganzen Satz und bindet referenzierte Dateien. Ein Fehler beendet die Kandidatenermittlung. Die Queue erhält deshalb keine neun gültigen Deklarationen neben einer fehlerhaften zehnten. Ein neuer Retry im Handler ändert daran nichts.

**Konsequenz.** Der Sollstand muss die Unterscheidung zwischen gültiger, identifizierbarer fehlerhafter und fehlender Deklaration erhalten. Kann die Quelle eine Identität nicht bestimmen, ist die Menge der Identitäten unvollständig. Ein Fehler beim Abruf des gesamten Baums ist davon verschieden. Dann bleibt der letzte brauchbare Stand wirksam. Bei einem lesbaren Stand mit lokalen Fehlern bleiben die fehlerhaften Deklarationen sichtbar und blockieren ihre eigenen Änderungen. Nie stillschweigend einen ungültigen Eintrag aus einer älteren Revision beimischen. Der Offline-Stand enthält auch die referenzierten Git-Dateien und die Information über unvollständige Identitäten.

### 3. Ein Lookup nach Namen kann weder Umbenennung noch Verlust beweisen

[Applier.read](../../projects/incus-ops/internal/reconcile/applier.go) liest über den deklarierten Namen. Ein 404 liefert an dieser Stelle eine leere Beobachtung. Der [Observer](../../projects/incus-ops/internal/observer/resources.go) kennt die Abdeckung eines Bereichs, seine veröffentlichten Instanz- und Volume-Beobachtungen enthalten jedoch keine direkt nutzbare Zuordnung von Tracking-ID zu Inkarnation. [MapInput und retain](../../projects/incus-ops/internal/engine/queue.go) ziehen Journal-Einträge für weggefallene Ressourcen heran.

**Konsequenz.** Der Arbeitsvorrat ergibt sich aus der Vereinigung deklarierter Identitäten und beobachteter Verwaltungszuordnungen. Eine Umbenennung muss auch die bisherige Identität erneut prüfen lassen. Eine leere Namensabfrage begründet erst zusammen mit hinreichender Sicht auf den relevanten Bereich und ausgeschlossener Umbenennung eine Neuerstellung. Ein unbekanntes Mitglied darf nicht als leeres Inventar gelten. Ein fremder Kopiemarker allein begründet weder Löschung noch Secret-Zugriff.

### 4. Die heutige Pruning-Entscheidung kann die falsche Richtlinie verwenden

[updatePruneTargets](../../projects/incus-ops/internal/journal/prune.go) liest Delete aus dem vorherigen Snapshot und prüft separat die vorhandene Applied-Zuordnung. Beispiel: Retain ist wirksam. Ein neuer Snapshot deklariert Delete, die Anwendung scheitert, der nächste Snapshot entfernt die Instanz. Aus dem vorherigen Snapshot allein folgt keine wirksame Delete-Freigabe. Zusätzlich beschränkt [workQueue.prune](../../projects/incus-ops/internal/engine/prune.go) den Pfad auf Instanzen.

**Konsequenz.** Die wirksame Richtlinie gehört zur eindeutig zugeordneten Inkarnation. Eine Änderung ist ab der nachweisbaren Übernahme dieser Richtlinie wirksam. Eine andere, unabhängige Konfigurationsabweichung setzt sie nicht zurück. Fehlende oder widersprüchliche Evidenz erlaubt kein Delete. Für Altbestände ohne entsprechenden Nachweis darf der neue Default kein rückwirkendes Delete erzeugen.

### 5. Die Betriebslogik verteilt sich auf mehrere Aufrufer

[Queue](../../projects/incus-ops/internal/engine/queue.go), [gebundener Start](../../projects/incus-ops/internal/engine/bound.go), [Pruning](../../projects/incus-ops/internal/reconcile/prune.go) und [Recovery](../../projects/incus-ops/internal/reconcile/applier.go) unterscheiden frühere Phasen. [status_orphans.go](../../projects/incus-ops/internal/engine/status_orphans.go) interpretiert diese erneut. Bei einer geänderten Revision können die Antworten auf „Was ist jetzt zu tun?“ und „Warum hängt es?“ auseinanderlaufen.

**Konsequenz.** Die Entscheidung liefert auch den beobachtbaren Grund für Warten, Konflikt oder Konvergenz. Die Statusausgabe projiziert diesen Grund und die getrennte Gesundheitsbeobachtung. Ein erfolgreicher API-Aufruf allein genügt nicht als Konvergenzbeleg. Der Status besitzt keine eigene Recovery-Logik.

### 6. Ein verbrauchter Refresh belegt keine Aktivierung

[secretRefreshControl.consume](../../projects/incus-ops/internal/engine/secret_refresh.go) und [RefreshClaim](../../projects/incus-ops/internal/journal/refresh.go) vermeiden wiederholte Neustarts. Ein Abbruch nach Verbrauch und vor dem Start kann die Aktualisierung verlieren. Das Zielmodell priorisiert die wirksame Fassung.

**Konsequenz.** Die relevante Frage lautet, welche Fassung für diese Inkarnation bereitsteht oder beim aktuellen Start übernommen wurde. Eine alte Broker-Sitzung, die bloße Zustellung und ein laufender Prozess beantworten jeweils nur einen Teil davon. Live und Restart behalten unterschiedliche Erfolgskriterien. Ein weiterer Start braucht weiterhin eine aktuelle Freigabe und einen sachlichen Grund. Ein fehlender Empfangsbeleg darf keine unbeschränkte Neustartfolge erzeugen.

## Empfohlene Module und Interfaces

Die Namen bezeichnen Verantwortlichkeiten im bestehenden Reconciler. Sie verlangen weder zusätzliche Prozesse noch je ein neues Go-Package.

| Modul | Interface aus Sicht des Aufrufers | Im Modul gekapselte Implementation |
| --- | --- | --- |
| Sollstand | Welche Deklaration gilt für diese Identität? Ist eine Entfernung aktuell belegbar? | Git, Offline-Stand, Rendern, lokale Fehler, Vollständigkeit, Quellenbindung |
| Inventar | Welches Objekt gehört zu dieser Identität? Ist die Aussage hinreichend belegt? | Bereich, Member, Name, Marker, Inkarnation, Kopie, Kollision, Beobachtungslücken |
| Ressourcenabgleich | Gleiche diese Identität ab und erkläre das Ergebnis. | Auswertung von Soll und Ist, Abhängigkeiten, Auswahl und Ausführung der nächsten Änderung, erneute Beobachtung |
| Material | Darf diese Inkarnation starten? Welche Fassung ist bereitgestellt oder aktiviert? | Provider, Broker, Widerruf, Sitzung, Live- und Restart-Wirkung, Vertrauensbeziehung |
| Gesundheitsprüfung | Welche aktuelle Aussage erlaubt die konfigurierte Prüfung? | Incus-Status und Anwendungsprüfungen unabhängig von Git-Erreichbarkeit |

Die Queue übergibt eine Identität und übernimmt Terminierung, Zusammenfassung von Ereignissen und Serialisierung. Sie erhält Ergebnis, Grund und gegebenenfalls den Bedarf für eine erneute Prüfung. Keine Journal-Revision, kein Intent und kein Aufrufprotokoll aus Prepare, Submit und Commit gehören in dieses Interface. Der Aufrufer muss keine Schrittfolge fortschreiben.

Im Ressourcenabgleich liegt eine reine Entscheidung über den nächsten Schritt. Die vorhandenen [Planfunktionen](../../projects/incus-ops/internal/reconcile/plan_pure.go) sind ein Ausgangspunkt. Die frühere Feldliste entfällt für deklarierbare lokale Werte. Die Trennung von lokalen, geerbten und von Incus erzeugten Eigenschaften bleibt nötig. Der Incus-Adapter übersetzt den Schritt auf den nativen Typ und gibt beobachtbare Ergebnisse zurück. Der Ressourcenabgleich bleibt der einzige Writer für die Instanz. Der Broker darf keinen konkurrierenden Neustart veranlassen.

### Beispiel eines vollständigen Durchlaufs

Eine Instanz steht nach dem Abbruch eines Wechsels von A nach B. Git verlangt inzwischen C. Der Abgleich klärt zuerst die Zuordnung und ob noch ein Austausch wirkt. Solange B läuft, wartet er. Danach prüft er das tatsächlich vorhandene Image. Ist C bereits vorhanden, entfällt jeder weitere Austausch. Andernfalls gelten die Freigaben für einen Root-Ersatz und die Schutzregeln für persistente Daten. Nach dem Austausch folgt eine neue Beobachtung. Vor dem Start werden das aktuelle Laufziel, die Inkarnation und die Freigabe für die aktuelle Konfiguration erneut geprüft. Ein inzwischen deklariertes Stopped verhindert den Start.

Das Ergebnis für denselben beobachteten Zustand muss nach Prozessneustart identisch sein. Ein weiterer Git-Commit darf unabhängige Schritte nicht verhungern lassen. Vor einem Eingriff sind die dafür relevanten Vorgaben und die Zielzuordnung erneut zu prüfen.

## Was bleibt, was entfällt?

| Heutiges Konzept | Bewertung nach dem Löschtest |
| --- | --- |
| COSI, Events, erneute Inventur und Serialisierung | Behalten. Ohne diese Funktionen müssten Aufrufer Änderungen, verlorene Ereignisse und konkurrierende Arbeit selbst koordinieren. |
| Gemeinsames Fresh-Gate für alle Änderungen | Ersetzen durch Verwendbarkeit des Sollstands und gesonderten Nachweis der Entfernung. |
| Feldhistorie und manuelle Adoption für eindeutig zuordenbare Ressourcen | Entfallen. Die vollständige Verantwortung und die aktuelle Zuordnung bestimmen das Ergebnis. |
| Generische Pending-Phasen, Recovery-Freigaben und eigene Deutung im Status | Im Zielmodell ersetzen durch erneuten Abgleich. Die Prüfung laufender nativer Wirkungen bleibt erforderlich. |
| Clusterbindung, Member-Zuordnung, Schlüssel, Broker-Pins und Widerrufe | Behalten. Ohne sie lassen sich Empfänger und Autorisierung nach einem Neustart nicht verlässlich unterscheiden. |
| Token für genau einen Refresh-Versuch | Als Erfolgskriterium ersetzen durch die aktivierte Fassung. Schutz vor unzulässigen Wiederholungen bleibt Aufgabe des Materialmoduls. |
| Persistenter Cache und wirksame Löschrichtlinie | Behalten. Sie beantworten Fragen, die ein aktueller Incus-Name und ein Git-Commit allein nicht beantworten. |

## Aussagekraft von Incus-Metadaten

Ein lokal gesetztes `user.*`-Feld kann selbst die geltende Entscheidung ausdrücken, etwa die Löschrichtlinie einer eindeutig zugeordneten Inkarnation. Für die Wirkung eines anderen Aufrufs ist es nur ein Hinweis. Ein Abbruch zwischen beiden Schreibvorgängen kann den Marker vor- oder nachlaufen lassen. Kopierte oder wiederhergestellte Metadaten können veraltet sein.

| Risiko | Nutzen eines Markers | Verbleibende Grenze |
| --- | --- | --- |
| Inkarnation eines Custom Volumes | Den beim Zuordnen beobachteten Erstellungszeitpunkt mit dem aktuellen `created_at` vergleichen. Eine Abweichung stellt die Zuordnung infrage. | Beim [Kopieren im selben Pool](https://github.com/lxc/incus/blob/v7.7.0/internal/server/storage/backend.go#L6064-L6128) kann die Konfiguration mitwandern, während Incus einen neuen Zeitpunkt setzt. Weder Zeitgleichheit noch ein Hash kopierter Felder beweist Identität. Restore, Migration und Kopien über Poolgrenzen sind gesondert zu prüfen. |
| Löschen nach Namen | Die Zugehörigkeit, Inkarnation und wirksame Richtlinie vor dem Löschen prüfen. | Die [ETag-Prüfung beim Volume-Update](https://github.com/lxc/incus/blob/v7.7.0/cmd/incusd/storage_volumes.go#L2541-L2548) ist keine Bedingung für das spätere DELETE. Weder [Instance-DELETE](https://github.com/lxc/incus/blob/v7.7.0/cmd/incusd/instance_delete.go#L52-L100) noch [Volume-DELETE](https://github.com/lxc/incus/blob/v7.7.0/cmd/incusd/storage_volumes.go#L2822-L2930) vergleicht den erwarteten Marker des Aufrufers. |
| Aktivierung von Secrets | Eine nicht geheime Versionsreferenz kann eine belegte Übergabe für den konkreten Start wiedererkennbar machen. | [Init](../../projects/incus-ops/internal/initwrap/exec.go) ruft die [Bestätigung](../../projects/incus-ops/internal/initwrap/resolve.go) nach der Aufbereitung und vor dem Prozesswechsel auf. Die Bestätigung kann verloren gehen, der Prozesswechsel kann danach scheitern. Ein Marker beweist weder einen erfolgreichen Start noch das Einlesen durch die Anwendung. Keine Secret-Werte oder direkt erratbaren Werthashes hinterlegen. |
| Unterbrochener Root-Ersatz oder Löschvorgang | Sollbezug und tatsächliches Ergebnis vergleichen, etwa Basisimage, Konfiguration und Mounts. | Der [OCI-Rebuild](https://github.com/lxc/incus/blob/v7.7.0/cmd/incusd/instance.go#L312-L363) wendet nach dem Root-Ersatz noch OCI-Konfiguration an. Ein Image-Treffer allein belegt daher keinen vollständigen Abschluss. Beim Löschen verschwindet auch der Marker. Vor Wiederholung müssen Ziel, laufende Wirkung und verbleibende Abweichung feststehen. |

Für diese vier Fälle gibt es keinen Anlass, allgemeine Operationsphasen in `user.*` abzulegen. Die Befunde beruhen auf den genannten Quellpfaden von Incus 7.7.0 und incus-ops. Ein Laufzeitnachweis steht aus.

## Grenzen des Entwurfs

**Unmanaged.** Ein verpasster Absturz und ein absichtlicher Stopp können gleich aussehen. Bei Unmanaged ist der vereinbarte Verzicht auf das Nachspielen unbelegter Ereignisse entscheidend. Ein beobachteter Startanlass bei noch fehlender Secret-Freigabe darf nur für dieselbe Inkarnation gelten. Running braucht diesen Sonderfall nicht.

**Aktivierung.** Der Verlust einer Bestätigung und eine ausgebliebene Aktivierung können zum gleichen Bild führen. Ohne eine Aussage zur tatsächlich aktiven Fassung kann der Reconciler weder garantieren, dass die letzte Änderung wirksam ist, noch unnötige Neustarts sicher ausschließen. Der Entwurf akzeptiert einen zusätzlichen zulässigen Neustart. Bleibt auch danach die Wirkung unklar, darf das Fehlen dieser Bestätigung allein keinen weiteren Neustart auslösen. Die Beobachtung muss weiterlaufen.

**Namensbasierte Löschung.** [DeleteWorkload](../../projects/incus-ops/internal/incusapi/prune.go) übergibt nach der letzten Prüfung nur den Namen. Bei konkurrierendem Austausch zwischen Prüfung und DELETE schützt auch ein lokales Journal die neue Instanz nicht. Für diesen Pfad bleibt der einzelne Writer eine reale Voraussetzung. Der aktuelle Writer weist zudem den Member-Pfad zurück. Für Custom Volumes fehlt der gleichwertige Nachweis der Inkarnation. Die Spezifikation alleine liefert keine sichere native Löschgarantie.

**Unklare oder verzögerte Wirkungen.** Eine verlorene Antwort erlaubt weder eine pauschale Wiederholung noch unbegrenztes Warten auf einen verschwundenen Operationseintrag. Pro Wirkung muss geklärt sein, ob das Ergebnis ablesbar ist, ob der Auftrag noch wirken kann und ob Wiederholung unschädlich ist. Sind zwei Vorgeschichten trotz aller verfügbaren Fakten ununterscheidbar und erfordern verschiedene Aktionen, bleibt ein enger dauerhafter Nachweis gerechtfertigt. Besonders zu prüfen sind Disk-Import, Root-Ersatz, Broker-Aktivierung und Management-Handoff.

**Bestandsübergang.** Die aktuelle Clusterbindung, wirksame Richtlinien, Zuordnungen und Vertrauensdaten müssen vor dem Wegfall ihrer bisherigen Quelle erhalten sein. Eine gültige Zuordnung lässt sich nur bei eindeutiger Übereinstimmung übernehmen. Die automatische Migration darf keine zweite schreibende Instanz und keine neue Löschfreigabe aus einem bloßen Default erzeugen. Das bestehende Journal darf daher nicht als erster Schritt gelöscht werden.

## Prüfung über die Interfaces

| Testaufbau | Beobachtbares Ergebnis |
| --- | --- |
| Git B lesen, Incus unerreichbar, Prozess neu starten, nur Incus kommt zurück | Konfigurationsänderung aus B erfolgt. Kein Pruning. Der falsche Zielcluster erhält keine Änderung. |
| Ein ungültiges Dokument neben neun gültigen, danach unlesbare Identität | Neun konvergieren weiter. Erst die unlesbare Identität sperrt globales Pruning. |
| Retain wirksam, Delete nur eingelesen, Deklaration fällt weg | Kein Löschaufruf. Im Gegenfall gilt die letzte tatsächlich wirksame Richtlinie. |
| Umbenennung, Kopie, Namenskonflikt, Freigabe des Namens | Kein zweites Original, keine Mutation der Kopie. Nach Freigabe Korrektur ohne manuellen Reset. |
| Crash vor und nach jedem nativen Aufruf beim Wechsel A nach C | Kein konkurrierender Root-Ersatz. Nach Ende der Störung Konvergenz auf das aktuelle Ziel. |
| Broker verliert Sitzung vor Start, Antwort nach Aktivierung geht verloren | Kein Start ohne aktuelle Freigabe, kein erneuter Neustart bei belegter Aktivierung. |
| Running, TCP-Probe schlägt fehl, Git offline | Laufziel erfüllt, Gesundheitsstörung sichtbar. Kein automatischer Rebuild. |

Den Sollstand über einen lokalen Git-Baum und einen Neustart mit demselben Cache prüfen. Den realen Incus-Client gegen den vorhandenen [Cluster-Testserver](../../projects/incus-ops/internal/incusapi/clusterfake/clusterfake.go) prüfen. Für verzögerte Wirkungen und verlorene Antworten ist sein Verhalten gezielt zu erweitern. Für die eigene Broker-Kommunikation liefert der [RPC-Test](../../projects/incus-ops/internal/engine/secret_refresh_rpc_test.go) einen Ausgangspunkt. Abbrüche an den Aufrufgrenzen simulieren und anschließend nur den nach außen sichtbaren Zustand und die ausgelösten Wirkungen prüfen. Tests interner Journalphasen erst ablösen, wenn ihr fachlich relevantes Verhalten über diese Interfaces geprüft ist.

## Reihenfolge der Umstellung

Zuerst die extern beobachtbaren Fälle festhalten und den Sollstand vom Verbindungsaufbau lösen. Dann Inventar und Zuordnung für deklarierte sowie entfallene Ressourcen gemeinsam prüfen. Neue Entscheidungen lassen sich zunächst ohne Schreibrechte mit dem bisherigen Ergebnis vergleichen. Der Wechsel des Writers erfolgt je Verantwortung ohne parallele Schreibpfade. Erst wenn die verbleibenden dauerhaften Fakten einen verifizierten Eigentümer haben, können entfallene Journalpfade, CLI-Freigaben und Statusfelder gemeinsam entfernt werden.

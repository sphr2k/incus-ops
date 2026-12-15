# Reconciliation ohne Operationsjournal

Fachliche Prüfung des [Zielmodells](../adr/043-resource-lifecycle.md). Das Modell ist angenommen und mit #610 umgesetzt (Journal entfernt in #624, v0.51.0). Die Beispiele erläutern die Entscheidung und bleiben Prüfmaßstab. Sie belegen aber nicht das Laufzeitverhalten unter Störung.

## Noch nicht belegte Garantien

Der Ausfall vom 15. Dezember 2026 in #633 belegt die Konvergenz nach Wiederkehr. Nicht belegt sind:

- **Unabhängiger Fortschritt während einer Störung:** Ob Ressourcen ohne Abhängigkeit zur gestörten Quelle während eines Git- oder Incus-Ausfalls weiter konvergieren, ist nicht gezeigt.
- **Berechtigungen über Inkarnationen hinweg:** Dass Freigaben einer Inkarnation nicht auf eine Kopie übergehen, ist nicht gezeigt.
- **Verlässliche Kopieerkennung:** Wie eine Kopie sicher als neue Inkarnation erkannt wird, lässt [ADR-043](../adr/043-resource-lifecycle.md) offen.

## Prüfmaßstab

Nach einem Abbruch steht keine lokale Chronik begonnener oder abgeschlossener Aufträge zur Verfügung. Lassen zwei Vorgeschichten dieselben beobachtbaren Fakten zurück, müssen sie dieselbe fachliche Entscheidung erlauben. Andernfalls fehlt eine entscheidende Information oder die geforderte Garantie verlangt eine Unterscheidung nach der Vergangenheit.

Ein dauerhaft bekannter Sollzustand, die Zuordnung einer Ressource und eine geltende Berechtigung sind jeweils aktuelle Fakten. Die Folge der Aufträge, die dazu führte, ist eine andere Information.

## Invarianten aus dem bestätigten Modell

1. **Aktuelles Soll.** Git bestimmt die deklarierbaren Vorgaben. Bei Ausfall gilt der zuletzt erfolgreich ermittelte Stand über Neustarts hinweg, auch vor seiner ersten Anwendung. Überholte Zwischenstände erzeugen keine nachzuholenden Aktionen.
2. **Beobachtetes Ist.** Eine passende Ressource ist konvergiert, wenn alle aktuellen Vorgaben erfüllt sind. Eine verlorene Antwort ändert daran nichts. Fehlende Sicht auf ein Ziel beweist dessen Abwesenheit nicht.
3. **Eindeutige Zuordnung.** Bereich, Typ und deklarierter Name bestimmen die Identität. Die eindeutige Zuordnung einer Inkarnation hat Vorrang vor Adoption nach Namen. Kopierte Metadaten übertragen weder Verwaltungszugehörigkeit noch Secret-Berechtigungen. Bei belegtem Zielnamen bleiben beide Instanzen unangetastet, bis die Kollision entfällt.
4. **Vollständige Verantwortung.** Für deklarierbare Einstellungen gilt das Soll einschließlich entfernter lokaler Overrides. Incus-eigene Laufzeitdaten bleiben außerhalb dieser Verantwortung.
5. **Unabhängiger Fortschritt.** Nur tatsächliche Abhängigkeiten übertragen einen Fehler auf andere Ressourcen. Eine unlesbare Identität pausiert zusätzlich das gesamte Pruning. Die übrige Selbstheilung läuft weiter.
6. **Automatische Erholung.** Sobald eine Abweichung wieder eindeutig und sicher korrigierbar ist, geht es ohne gesonderte Recovery-Freigabe weiter. Eine unklare Antwort allein begründet weder dauerhaften Stillstand noch eine blinde Wiederholung.
7. **Verlust und Entfernung.** Eine nachweislich fehlende deklarierte Ressource wird wiederhergestellt, ein verlorenes Datenvolume leer. Für die umgekehrte Richtung gilt die [Pruning-Regel](RECONCILIATION.md#entfernen-aus-git). Retain bewahrt die Zuordnung und setzt die Verwaltung aus.

## Durchgespielte Unterbrechungen

Die Folgerungen für noch offene Garantien sind Prüfannahmen.

| Unterbrechung | Nach Wiederkehr beobachtbar | Folgerung |
| --- | --- | --- |
| Hoststart oder Prozessende bei fehlender Secret-Freigabe | Gebundene Instanz steht trotz Running | Nur der Reconciler veranlasst den Start, sobald die benötigten Secrets für diese Inkarnation freigegeben und verfügbar sind. Ein früherer erfolgreicher Start reicht dafür nicht aus. |
| Unmanaged mit autoRestart, Instanz steht | Der Anlass ist nach einer Unterbrechung unbekannt | Ohne belegten Absturz bleibt die Instanz stehen. Nur Running garantiert die selbstständige Rückkehr zum Laufziel. |
| Running mit automatischem Wiederanlauf nach Absturz oder vor dem ersten Start | Instanz steht | Gleiche Laufabsicht. Ein dauerhafter Startnachweis oder Versuchszähler ist dafür entbehrlich. |
| Antwort auf Create verloren | Richtige Instanz erfüllt das Soll | Fertig. Der ursprüngliche Auftragsabschluss ist unerheblich. |
| Create angenommen, Objekt noch unsichtbar | Dieselbe Momentaufnahme wie bei verlorenem Auftrag | Weiter beobachten. Erst wenn die Wirkung geklärt oder eine Wiederholung nachweislich unschädlich ist, lässt sich sicher fortfahren. |
| Änderung scheitert nach Teilfortschritt | Zwei von drei Einstellungen stimmen | Nur die verbleibende Abweichung zählt. Ist der alte Auftrag noch wirksam, muss dessen mögliche Wirkung berücksichtigt werden. |
| Stopp für Wechsel A nach B, danach Git C | Instanz steht auf A, kein laufender Austausch | Bei zulässigem Root-Ersatz zählt C. Für B besteht keine eigene Verpflichtung. |
| Austausch nach B läuft, Git verlangt C | Der alte Austausch kann noch wirksam werden | Keinen konkurrierenden Austausch herleiten. Nach Abschluss das tatsächliche Ergebnis gegen C bewerten. |
| Austausch abgeschlossen, Start fehlt | Zielimage, Mounts und Konfiguration stimmen, Instanz steht | Nur der zulässige Start fehlt. Ein Startfehler allein rechtfertigt keinen weiteren Root-Ersatz. |
| Antwort auf Delete verloren, Name erneut belegt | Das frühere Ziel ist verschwunden, ein anderes Objekt trägt den Namen | Ein früherer Löschauftrag belegt keine Freigabe für das neue Objekt. Zuordnung und Löschberechtigung neu bewerten. |
| Mitglied im Cluster nicht sichtbar | Ein anderer Server zeigt das Volume nicht | Keine gesicherte Verlustfeststellung. Unabhängige Ressourcen bleiben bearbeitbar. |
| Git B gecacht, Incus kehrt vor Git zurück | Zuletzt angewendet A, B entfernt ein Volume und ändert ein Limit | Limit aus B anwenden. Keine Löschung bis zur erneuten Prüfung von Git. |
| Retain wurde nur in Git gesetzt, dann Deklaration entfernt | Die letzte wirksame Richtlinie ist Delete | Bei erfüllten Pruning-Bedingungen löschen. Eine nie angewendete Zwischenrevision ändert die Richtlinie nicht. |
| Lokaler Rename und Namenskollision | Alte Zuordnung bleibt erkennbar | Beide Instanzen unangetastet lassen. Nach Freigabe des Namens automatisch korrigieren. |
| Image- oder Disk-Import unterbrochen | Ein Artefakt ist sichtbar | Nur ein eindeutig zur Quelle passendes und vollständiges Ergebnis belegt Erfolg. Der Name allein beantwortet diese Frage nicht. |

## Wo die Vergangenheit einen Unterschied machen kann

| Gleicher sichtbarer Ausschnitt | Zwei mögliche Vorgeschichten | Entscheidender Unterschied |
| --- | --- | --- |
| Git enthält kein Volume mehr, das Volume trägt dieselbe Tracking-ID | Retain war wirksam oder Delete war wirksam | Die letzte wirksame Richtlinie muss über das Entfernen hinaus feststellbar bleiben. Unbekannt ist kein Beleg für Delete. |
| Instanz läuft, Secret hat dieselbe aktuelle Version | Neustart für diese Version hat bereits stattgefunden oder steht aus | Eine Garantie gegen doppelte Neustarts verlangt ein unterscheidbares Ereignis oder eine beobachtbare Wirkung. Ein laufender Prozess allein belegt die übernommene Version nicht. |
| Gleichnamige Instanz läuft mit derselben Konfiguration | Ursprünglicher Empfänger oder Ersatzinstanz | Die fachliche Identität allein belegt keine Berechtigung zum Bezug von Secrets. Der Bezug zur tatsächlich autorisierten Instanz bleibt zu prüfen. |
| Broker präsentiert einen Schlüssel | Bisher vertrauter Schlüssel oder unautorisierter Wechsel | Kontinuität des Vertrauens verlangt einen unabhängigen Bezugspunkt, falls die bestehende Garantie erhalten bleibt. |
| Ressource fehlt laut aktueller Abfrage | Auftrag ging verloren oder wird erst später sichtbar | Auch ein lokal gespeicherter Sendeversuch beweist nicht, ob Incus den Auftrag angenommen hat. Bei uneindeutiger Wirkung sind sichere Wiederholbarkeit oder spätere Aufklärbarkeit Voraussetzungen für automatischen Fortschritt. |

## Prüfbeispiel für die Zuordnung nach einer Kopie

Eine manuell umbenannte Instanz und eine Kopie, deren Original inzwischen fehlt, können dieselbe Tracking-ID tragen. Ein Hash über mitkopierte Eigenschaften liefert in beiden Fällen denselben Wert. Für die Unterscheidung braucht es einen unabhängigen, beim Kopieren wechselnden und beim Umbenennen stabilen Bezugspunkt.

Beim regulären Kopieren einer Instanz mit Incus 7.7.0 bleiben [Benutzerfelder erhalten, während volatile.uuid entfällt](https://github.com/lxc/incus/blob/v7.7.0/internal/instance/config.go#L2106-L2128). Incus [vergibt bei fehlender UUID eine neue](https://github.com/lxc/incus/blob/v7.7.0/internal/server/instance/instance_utils.go#L804-L808). Die beim Zuordnen beobachtete UUID ist damit ein Kandidat für den Vergleich mit der aktuellen UUID. Eine Abweichung belegt eine unklare Zuordnung, keine bestimmte Ursache. Für [Custom Volumes](https://github.com/lxc/incus/blob/v7.7.0/shared/api/storage_pool_volume.go#L120-L159) ist keine gleichwertige Kennung belegt. Dies ist eine Quellcodebeobachtung, keine Laufzeitgarantie oder Festlegung des Verfahrens.

## Einordnung des heutigen Codes

- [Pruning](../../projects/incus-ops/internal/reconcile/prune.go) leitet die Löschung aus dem beobachteten Incus-Objekt ab. Der Schlüssel `user.incus-ops.deletion-policy` muss `Delete` lauten. Ein früherer Snapshot erteilt keine Löschberechtigung.
- [Startentscheidung](../../projects/incus-ops/internal/journal/operation.go) berücksichtigt Starts und Wiederholungen. Die separate Wiederanlaufentscheidung aus [ADR-037](../adr/037-power-policy-host-start.md) entfällt im [Zielmodell](../adr/043-resource-lifecycle.md#betriebszustand).
- [Refresh](../../projects/incus-ops/internal/journal/refresh.go) nimmt heute einen verpassten Neustart in Kauf, um eine Wiederholung zu vermeiden. Im [Zielmodell](../adr/043-resource-lifecycle.md#wirksame-konfiguration-und-secrets) zählt die wirksame Fassung. Ein zusätzlicher zulässiger Neustart ist bei unklarem Ausgang möglich.
- [Rebuild](../../projects/incus-ops/internal/reconcile/rebuild.go) vergleicht unter anderem das Basisimage. Ob nach jeder Unterbrechung der tatsächliche Zustand einschließlich der Rootdisk feststellbar ist, ist damit nicht bewiesen.
- [Broker-Vertrauen](../adr/042-pinned-self-signed-broker-control.md) und [Freigaben](../../projects/incus-ops/internal/journal/member_policy.go) erfüllen eigene Zwecke. Aus dem Wegfall eines Operationsjournals folgt keine Erlaubnis, sie zu vergessen.

## Ergebnis

Für die bestätigte Konvergenz ist bisher keine allgemeine Auftragschronik begründet. Feldhistorie, das Nachspielen von Zwischenrevisionen und ein zusätzlicher Abschlussnachweis bei bereits erfülltem Soll entfallen als fachliche Anforderungen. Ob jede heute unterstützte Operation ohne dauerhaften Einzelnachweis auskommt, bleibt insbesondere bei verzögerten Wirkungen, Startanlässen unter Unmanaged und Vertrauensentscheidungen offen.

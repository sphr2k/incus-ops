# ADR-043 — Identität und Lebenszyklus deklarierter Ressourcen

**Status** Angenommen am 13. Dezember 2026, umgesetzt mit #610 (Journal entfernt in #624, v0.51.0). Ausfallnachweis in #633.

Als Maßstab dienen die getrennte [Quellenermittlung](https://fluxcd.io/flux/components/source/gitrepositories/) und [wiederholte Anwendung bei Flux](https://fluxcd.io/flux/components/kustomize/kustomizations/) sowie die Unterscheidung von [Synchronisation](https://argo-cd.readthedocs.io/en/stable/user-guide/auto_sync/) und [Gesundheit bei Argo CD](https://argo-cd.readthedocs.io/en/stable/operator-manual/health/). incus-ops entscheidet pro Ressource und behält die Selbstheilung bei Git-Ausfall bei.

## Kontext

Incus erlaubt lokale Umbenennungen. Ein Vergleich allein über den aktuellen Incus-Namen könnte eine umbenannte Instanz für verschwunden halten. Eine zusätzliche, vom Betreiber gepflegte UUID würde dagegen jede Deklaration um eine zweite Identitätsangabe erweitern.

## Entscheidung

Für deklarierte Instanzen und StorageVolumes bestimmen Verwaltungsbereich, Ressourcentyp und Name in Git die Identität. Manifeste benötigen dafür keine UUID. Die Tracking-ID am Incus-Objekt hält die Zuordnung auch dann fest, wenn der tatsächliche Name abweicht.

Ändert sich der Name in Incus, korrigiert incus-ops die Abweichung am zugeordneten Objekt und erhält dessen Daten. Ändert sich der deklarierte Name in Git, entfällt die alte Deklaration und eine neue entsteht. Für die alte Ressource gelten Pruning und Löschrichtlinie. Die neue Ressource übernimmt die Daten der alten nicht automatisch. Separat deklarierte Volumes behalten ihre eigene Identität.

incus-ops verantwortet die gesamte deklarierbare Konfiguration. Die Adoption erfolgt automatisch. Manuell ergänzte lokale Einstellungen können dadurch verloren gehen. Von Incus verwaltete Laufzeitdaten liegen außerhalb dieser Verantwortung.

Eine eindeutige Zuordnung zur bestehenden Inkarnation hat Vorrang vor der automatischen Adoption. Belegt eine andere Instanz ohne Tracking-ID den deklarierten Namen, meldet incus-ops den Namenskonflikt und lässt beide Instanzen unangetastet. Unabhängige Ressourcen konvergieren weiter. Sobald der Name wieder frei ist, korrigiert incus-ops die Umbenennung automatisch und ohne gesonderte Freigabe.

Fehlt die Ressource in Incus, stellt incus-ops sie unter derselben fachlichen Identität wieder her. Fehlt ein deklariertes Datenvolume, entsteht ein leeres Volume. Die Anwendung darf damit wieder starten, wenn sie laufen soll. Das kann dazu führen, dass sie neue Daten anlegt, bevor verlorene Daten aus einem Backup wiederhergestellt wurden.

Fehlt die Deklaration in Git, gilt [die Pruning-Regel](../architecture/RECONCILIATION.md#entfernen-aus-git). Die globale Freigabe erlaubt es, Löschungen vorübergehend auszusetzen. Die individuelle Richtlinie erlaubt es, einzelne Ressourcen dauerhaft von der automatischen Löschung auszunehmen. Delete gilt standardmäßig auch für persistente Volumes. Wer Daten nach dem Entfernen der Deklaration behalten will, muss Retain vor dem Entfernen der Deklaration erfolgreich anwenden lassen.

Bei Retain bleibt die Zuordnung über die Tracking-ID bestehen. Solange die Deklaration fehlt, lässt incus-ops die Ressource unangetastet. Wird dieselbe Identität erneut deklariert, nimmt incus-ops die Verwaltung automatisch wieder auf. Ein zwischenzeitlich geänderter Name steht der Wiedererkennung damit nicht im Weg.

Für Pruning zählt die zuletzt erfolgreich angewendete Löschrichtlinie. Ein Git-Commit allein ändert sie nicht. Nach einem Ausfall muss incus-ops zwischenzeitliche Git-Stände für diese Entscheidung nicht nachspielen. Das gilt in beiden Richtungen, auch für einen nie angewendeten Wechsel von Retain auf Delete.

## Zuordnung bei Kopien

Eine Kopie ist eine neue Inkarnation. Durch das Kopieren der Metadaten erbt sie weder die Verwaltungszugehörigkeit noch die Secret-Berechtigungen des Originals. Eine lokale Umbenennung erhält dagegen die Inkarnation. Diese Unterscheidung gilt für Instanzen und deklarierte StorageVolumes.

incus-ops behandelt eine erkannte Kopie wie jede andere unverwaltete Ressource. Die mitkopierte Tracking-ID löst weder Driftkorrektur noch Pruning aus. Eine eigenständige Adoption folgt den üblichen Regeln. Die Berechtigung zum Bezug von Secrets muss sich aus der eigenen Zuordnung ergeben.

Ist die Zuordnung mehrdeutig, reicht die Tracking-ID allein für keine dieser Entscheidungen. Wie Incus eine [Inkarnation zuverlässig erkennen lässt](../architecture/JOURNAL-FREE.md#prüfbeispiel-für-die-zuordnung-nach-einer-kopie), bleibt Gegenstand des Architektur-Reviews.

## Betriebszustand

Die [Startmatrix](../architecture/MANIFESTS.md#startoptionen-im-zielmodell) legt die zulässigen Kombinationen fest. Running und Stopped sind dauerhafte Vorgaben. Bei Running korrigiert incus-ops auch einen manuellen Stopp. Eine dauerhafte Abschaltung erfordert Stopped. Die gesonderte Option `restartOnCrash` aus [ADR-037](037-power-policy-host-start.md) entfällt. Wiederholte Fehlstarts führen zu wachsenden Wartezeiten, die Laufabsicht bleibt bestehen.

Unmanaged gibt keinen dauerhaften Laufzustand vor. Nur hier lassen sich Start beim Hochfahren und Wiederanlauf nach einem unerwarteten Ende einzeln wählen. Beide sind ohne Angabe aus. Ein gestoppter Zustand allein belegt keinen dieser Anlässe. Ohne belegten Anlass bleibt die Instanz unverändert. Damit kann ein während einer Unterbrechung verpasster Anlass bei Unmanaged ausfallen. Wer auch dann einen Start benötigt, wählt Running.

Die [nativen Startoptionen](../architecture/MANIFESTS.md#native-startoptionen-im-manifest) bleiben incus-ops vorbehalten. Bei Instanzen mit Secret-Bindung bleiben beide nativen Schalter aus. Nur der Reconciler veranlasst automatische Starts, sobald Freigabe und Material für die aktuelle Inkarnation vorliegen. Unter Unmanaged sind Startoptionen bei Secret-Bindung nicht zulässig: Der Reconciler kann den Anlass (Hochfahren des Hosts, unerwartetes Ende) ohne gespeicherte Historie nicht belegen. Wer bei Secret-Bindung einen dauerhaften Start benötigt, wählt Running. Ohne Secret-Bindung kann Incus den Start übernehmen. Eine bereits laufende Instanz braucht keinen zweiten Start.

## Konvergenz und Gesundheit

Der Abgleich beurteilt, ob die beobachtete Ressource die wirksamen Vorgaben erfüllt. Bei fehlender Sicht ist diese Aussage unbekannt. Die Gesundheit beurteilt unabhängig davon die Betriebsfähigkeit anhand der vorgesehenen Prüfungen. Eine laufende, korrekt konfigurierte Instanz kann konvergiert sein, obwohl ihre Anwendung nicht antwortet. Ein fehlgeschlagener Gesundheitstest allein veranlasst weder Neustart noch Root-Ersatz oder Rollback.

Eine Abhängigkeit hält nur die Änderung zurück, für die sie tatsächlich erforderlich ist. Ein benötigtes Volume muss vor dem Start verfügbar sein. Die Gesundheit einer anderen Anwendung ist nur dann Voraussetzung, wenn die Deklaration diese Abhängigkeit ausdrücklich verlangt. Eine gemeinsame Revision erzwingt keine gemeinsame Bereitschaft.

## Wirksame Konfiguration und Secrets

Git bestimmt die Auswahl und die erlaubte Verwendung. Der Provider bestimmt den Inhalt. Maßgeblich ist die für die aktuelle Inkarnation wirksame Konfiguration. Eine frühere Zustellung an eine gleichnamige Instanz belegt keine aktuelle Berechtigung.

Bei Live zählt die erfolgreiche Bereitstellung der aktuellen Fassung. Ob die Anwendung eine bereitgestellte Datei eingelesen hat, ist eine gesonderte Frage. Bei Restart zählt die Aktivierung beim zulässigen Start. Mehrere ausstehende Änderungen werden zusammen nach dem aktuellen Soll beurteilt. Gestoppte Instanzen starten nicht allein wegen einer Rotation. Die bestehenden Freigaben für einen Neustart bleiben maßgeblich.

Ein bereits belegter Erfolg verhindert einen unnötigen Neustart. Bei verlorener Bestätigung prüft incus-ops die aktuelle Wirkung erneut. Ist sie nicht feststellbar, darf ein weiterhin erforderlicher und zulässiger Neustart nach Wartezeit erneut erfolgen. Damit kann es bei Ausfällen zu einem zusätzlichen Neustart kommen. Eine Garantie genau einer Ausführung entfällt. Eine unklare Antwort allein löst keine Neustartschleife aus.

Ein Ausfall des Providers ist kein Widerruf. Bereits laufende Instanzen werden allein deshalb nicht gestoppt. Neue Starts warten auf die erforderliche Freigabe und verfügbares Material. Ein bestätigter Widerruf beendet die Freigabe auch bei Retain oder pausiertem Pruning. Die Aufbewahrung des Incus-Objekts verleiht keinen weiteren Zugriff. Bereits ausgehändigte Werte lassen sich nicht zurückholen.

## Dauerhafte Informationen

Dauerhafte ressourcenbezogene Informationen gehören zur jeweiligen Ressource, soweit sie dort zuverlässig abgebildet werden können. Der Reconciler benötigt für den Abgleich keine eigene Historie seiner Handlungen. Die wirksame Löschrichtlinie muss mit der Ressource feststellbar bleiben, auch nachdem ihre Deklaration entfallen ist. Der [Prüfmaßstab für Ausnahmen](../architecture/JOURNAL-FREE.md) gilt insbesondere für mehrdeutige Zuordnungen und nicht unmittelbar beobachtbare Wirkungen.

## Konvergenz nach einer unterbrochenen Operation

Entscheidend ist der beobachtete Zustand der richtigen Ressource im Vergleich zum aktuellen Soll. Erfüllt sie alle Vorgaben, darf eine fehlende Antwort auf einen früheren Auftrag die Konvergenz nicht blockieren. Ein gesonderter Abschlussnachweis würde hier keine zusätzliche fachliche Gewissheit liefern. Daraus folgt keine Freigabe zur Wiederholung eines Auftrags, dessen Wirkung noch unklar ist.

Ist die Wirkung noch unklar, prüft incus-ops selbstständig weiter, ob und wie es den aktuellen Sollzustand erreichen kann. Eine verlorene Antwort allein darf weder dauerhaft blockieren noch eine manuelle Freigabe erfordern. Sobald die Voraussetzungen wieder gegeben sind, setzt incus-ops die notwendige Änderung selbstständig fort.

## Unabhängige Konvergenz

Eine gültige Git-Revision beschreibt einen gemeinsamen Sollzustand. Die Anwendung erfolgt pro Ressource. Scheitert eine Änderung, können unabhängige Ressourcen weiter konvergieren und Änderungen aus späteren Revisionen übernehmen. Die Zugehörigkeit zur selben Revision begründet keine Abhängigkeit.

Auch ein ungültiges Manifest blockiert unabhängige gültige Ressourcen nicht, sofern die betroffene Ressourcenidentität eindeutig feststeht. Die Deklaration zählt für das Pruning weiterhin als vorhanden. Ein Konfigurationsfehler darf daher keine Löschung dieser Ressource auslösen.

Lässt sich die Identität einer Deklaration nicht ermitteln, bleibt unklar, welche Ressource tatsächlich aus Git entfernt wurde. Deshalb ruht Pruning im gesamten Verwaltungsbereich. Gültige unabhängige Ressourcen übernehmen weiterhin Änderungen und korrigieren Abweichungen. Sobald wieder alle deklarierten Identitäten feststehen, gilt automatisch die normale Pruning-Regel.

Damit entfällt in beiden Fällen die globale Ablehnung der Revision aus [ADR-004](004-cosi-gitops.md).

## Eindeutigkeit und Pruning

Mehrere Deklarationen derselben Identität sind ein lokaler Fehler. Die Identität gilt als vorhanden. Bei unklarer Zuordnung zu mehreren Incus-Objekten unterbleiben Änderungen an den betroffenen Objekten, bis die Zuordnung wieder eindeutig ist. Fremde Verwaltungsbereiche werden nicht übernommen.

Pruning wird bei jeder Prüfung aus dem aktuellen Zustand abgeleitet. Ist es nach einer Pause wieder aktiv, werden weiterhin fehlende Deklarationen erneut bewertet. Eine zwischenzeitlich zurückgekehrte Deklaration hebt den Löschgrund auf. Eine unbekannte wirksame Löschrichtlinie belegt kein Delete. Ein belegtes Retain bleibt wirksam. Solange eine Ressource noch benötigt wird, wartet ihre Löschung auf die Auflösung der Abhängigkeit.

Ein unlesbarer Verwaltungsbereich, eine fehlende Quelle oder ein nicht bestimmbarer Pruning-Schalter dürfen keine Löschung auslösen. Eine gültige Deklaration des Verwaltungsbereichs mit ausdrücklich vollständigem, leerem Ressourcenbestand kann dagegen auch die letzte Ressource entfernen. Es gibt keine zusätzliche prozentuale Schwelle für Massenänderungen.

## Git vorübergehend nicht erreichbar

Solange incus-ops den letzten bekannten Sollzustand zur Verfügung hat, setzt es die Selbstheilung bei einem Git-Ausfall fort. Das schließt die Neuerstellung fehlender Ressourcen ein. Pruning ruht bis zur erneuten Prüfung des aktuellen Git-Stands. Eine während des Ausfalls in Git entfernte Ressource kann dadurch vorübergehend wieder entstehen.

Der zuletzt bekannte Sollzustand muss einen Neustart von incus-ops oder des gesamten Hosts überdauern und ohne Git verfügbar sein. Die Selbstheilung setzt sich automatisch fort, soweit die benötigten Images, Secrets und sonstigen Abhängigkeiten verfügbar sind. Die Kenntnis einer Commit-ID allein reicht dafür nicht aus. Eine Historie ausgeführter Operationen ist aus dieser Anforderung nicht ableitbar.

## Wiederanlauf nach einem Incus-Ausfall

Sobald Incus wieder erreichbar ist, gleicht incus-ops den aktuellen Sollzustand mit dem dann beobachteten Istzustand ab. Zwischenzeitliche Git-Revisionen begründen keine nachzuholenden Aktionen. Das gilt auch für eine inzwischen zurückgenommene Entfernung. Die Ermittlung des Sollzustands läuft unabhängig von seiner Anwendung weiter. Solange Git erreichbar ist, aktualisiert incus-ops den Git-Cache auch während des Incus-Ausfalls.

## Zeitversetzter Ausfall beider Systeme

Für die Anwendung zählt der zuletzt erfolgreich ermittelte Sollzustand. Sobald Incus wieder erreichbar ist, übernimmt es auch Änderungen, die incus-ops vor dem Git-Ausfall nur im Git-Cache sichern konnte. Ein Rückgriff auf den zuletzt angewendeten Stand würde bereits bekannte Änderungen verwerfen. Pruning bleibt bei unerreichbarem Git ausgesetzt. Für die spätere Löschentscheidung zählt weiterhin die zuletzt erfolgreich angewendete Löschrichtlinie der jeweiligen Ressource.

## Folgen für frühere Entscheidungen

- [ADR-005](005-state-journal.md) begründet das Journal unter anderem mit der Historie einzelner Felder. Diese Begründung entfällt. Die zuletzt erfolgreich angewendete Löschrichtlinie bleibt relevant. Die technische Abbildung und der Bedarf an Einzelnachweisen bleiben offen.
- [ADR-006](006-ownership.md) wird für Feldverantwortung, manuelle Adoptionsfreigabe und den Standard Retain abgelöst. Die Aufteilung zwischen Workloads und Infrastruktur bleibt unberührt.
- [ADR-007](007-instance-lifecycle.md) wird hinsichtlich der Löschvorgaben für deklarierte Instanzen abgelöst. Aus einer lokalen Umbenennung in Incus ergibt sich keine Freigabe zum Austausch der Rootdisk.
- [ADR-025](025-volume-lifecycle.md) wird hinsichtlich der pauschalen Aufbewahrung deklarierter Datenvolumes abgelöst. Für fremde Volumes und intern erzeugte Artefakte ergibt sich daraus keine Löschfreigabe.

[Ressourcenbegriffe](../../GLOSSARY.md) und [Betriebsfälle](../architecture/RECONCILIATION.md#fachliches-zielmodell) beschreiben den Geltungsbereich.

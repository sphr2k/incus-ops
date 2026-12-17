# Reconciliation

Dieses Dokument beschreibt, wie der Reconciler auf `main` arbeitet. Begriffe stehen im [Glossar](../../GLOSSARY.md). Die Entscheidungen zu Identität und Lebenszyklus stehen in [ADR-043](../adr/043-resource-lifecycle.md).

## Überblick

Git bestimmt die deklarierten Ressourcen. Incus liefert den beobachteten Istzustand. incus-ops vergleicht beide und wendet Änderungen über die native Incus-API an. Eine Git-Revision ist ein gemeinsamer Sollstand. Die Anwendung erfolgt pro Ressource.

## Git-Quelle

Der Reconciler ruft die Quelle über `-url`, `-ref`, `-path` und `-token-file` ab. Er wiederholt den Abruf im Abstand von `-poll-interval`.

Jeder neue Stand muss auf dem aktiven Commit aufbauen. incus-ops prüft dazu alle Eltern des Kandidaten. Eine Rückkehr auf einen älteren Commit oder eine geänderte Historie wird abgelehnt.

Ein Kandidat wird abgelehnt, wenn der Abruf, die Abstammung oder die Manifestprüfung scheitert. Der zuletzt aktive Stand bleibt wirksam. Die Quelle erhält den Status `source_unverified`. Scheitert die Prüfung erst nach der Aktivierung, lautet der Status `candidate_rejected` oder `candidate_invalid`. In diesem Fall bleibt der Abgleich gesperrt.

Jeder erfolgreich geholte Kandidat wird neben der Zustandsdatei gespeichert (`<journal>.git-snapshot`). Scheitert ein späterer Abruf, übernimmt incus-ops den gespeicherten Kandidaten, sofern er auf dem aktiven Commit aufbaut und sich von ihm unterscheidet. Diese Übernahme gilt ohne frische Git-Prüfung. Pruning bleibt deshalb ausgesetzt.

Nach einem Neustart wird der gespeicherte Stand geladen. Wirksam wird er erst nach dem ersten erfolgreichen Git-Abruf. Bis dahin wartet der Abgleich.

Ein Ausfall von Git hält Anlegen und Aktualisieren nicht an. Der letzte wirksame Stand bleibt die Grundlage. Pruning, Retain und Adoption benötigen eine frische Prüfung und ruhen bis dahin. Ist der Stand der Deklarationen unbekannt, unterbleibt jede Entfernung.

Während eines Incus-Ausfalls ruft incus-ops die Git-Quelle weiter ab und aktualisiert den Cache.

Der Befehl `incus-ops validate` prüft einen Git-Stand ohne Incus-Verbindung:

```sh
incus-ops validate --git-url https://github.com/example/incus-homelab.git --ref refs/heads/main
```

Mit `--accepted-revision` wird zusätzlich die Abstammung gegen einen zuvor akzeptierten Commit geprüft. Der Wert ist eine 40-stellige SHA-1-Commit-ID.

## Zustandsdatei

Der Reconciler speichert seinen dauerhaften Zustand in einer bbolt-Datei. Der Pfad steht im Flag `-journal`. `-initialize-journal` legt die Datei beim ersten Start an.

Die Datei enthält:

- die aktive Revision mit dem normalisierten Sollsnapshot und dem aktiven Commit,
- Ressourcenbindungen, Ownership-Marker mit den zuletzt angewendeten Feldwerten und Digests,
- bestätigte Image-Fingerprints,
- Inkarnations-IDs der Broker-Freigaben,
- Mitgliedsrichtlinien und die Platzierung im Cluster,
- den Trust-Zustand von Zertifikaten,
- Refresh-Ansprüche für Secret-Neustarts.

Wiederholungszähler, Wartezeiten nach Fehlstarts und der Speicher erzwungener Stopps liegen nur im Speicher des laufenden Prozesses. Nach einem Neustart beginnen sie neu.

Die Datei ist an eine Bindung gebunden. Sie umfasst:

- die Controller-ID aus `-controller-id`,
- die Cluster-ID des Incus-Servers aus `user.ui.incus-ops.cluster-id`,
- einen Hash aus Git-URL, Ref, Pfad und Projekt.

Beim Öffnen muss die Bindung übereinstimmen.

## Abgleich

### Identität

Eine Instanz wird über ihre native UUID (`volatile.uuid`) erkannt. Ein Volume wird über seinen Erstellungszeitpunkt erkannt. Der deklarierte Name gehört zur Identität.

### Marker und Adoption

Incus-Ops-eigene Objekte tragen die Marker `user.incus-ops.owner`, `user.incus-ops.source`, `user.incus-ops.resource-id`, `user.incus-ops.desired-hash` und `user.incus-ops.deletion-policy`. Jedes Anlegen, Aktualisieren und Übernehmen schreibt sie.

Ist keine lokale Zuordnung gespeichert, übernimmt incus-ops ein Objekt mit dem deklarierten Namen automatisch. Der Modus `-plan-adoption` verlangt stattdessen eine Freigabe über einen Digest. Die Übernahme schreibt nur die Marker und speichert die Feldpfade mit einem Digest der beobachteten Werte. Konfiguration, Geräte, Volume-Daten und Power bleiben unverändert.

Zeigt eine bestätigte Zuordnung auf eine andere native UUID, blockiert incus-ops den Zugriff. Bei Volumes blockiert ein abweichender Erstellungszeitpunkt ebenso.

### Verwaltete Einstellungen

Bei incus-ops-eigenen Instanzen gelten `limits.cpu`, `limits.memory`, `boot.autostart`, `boot.autostart.priority`, `boot.autostart.delay`, `boot.autorestart` und `security.protection.delete` als verwaltet. Eine Einstellung, die fehlt, entfernt den lokalen Override.

Auch andere lokale Konfigurationsschlüssel entfernt incus-ops, sofern sie nicht zu `volatile.*`, `image.*` oder `user.incus-ops.*` gehören.

Die Boot-Schlüssel leitet incus-ops aus `powerState`, Rolle und Bindung ab. Vererbte Profilwerte und native Defaults bleiben wirksam.

### Schreiben

Eine Instanz- oder Volume-Aktualisierung sendet den ETag als `If-Match`. Power-Änderungen senden keinen ETag. Schlägt die Bedingung fehl (HTTP 412), plant incus-ops nach etwa drei Sekunden neu.

Die Beschreibung eines Volumes wird vor dem Schreiben geprüft. Weicht sie vom Plan ab, plant incus-ops neu.

Ein Volume wird nur vergrößert. Dafür muss die bisherige Größe bekannt sein.

### Verlorene Antwort

Eine verlorene Antwort auf Anlegen oder Neustart wird nicht gespeichert. Der nächste Durchlauf beobachtet den Zustand:

- Ist das Objekt mit dem eigenen Marker sichtbar, übernimmt incus-ops es.
- Fehlt es nach Abschluss der Operationen, legt incus-ops es erneut an.

Der Zeitpunkt richtet sich nach der Wiederholung des Abgleichs.

### Abgelehnte native Änderung

Lehnt Incus eine Anfrage ab, meldet die Ressource `native_change_rejected` (HTTP 400, 403 oder 422). Scheitert die Anfrage auf andere Weise, meldet sie `native_change_failed`. Der Reconciler schreibt die bereinigte Incus-Meldung einmal je Ursache als Warnung in sein Log. Sie nennt das Gerät oder den Schlüssel. `lifecycle_change_required` meldet eine Änderung, die incus-ops unter der aktiven Lifecycle-Policy selbst ablehnt. `native_effect_unconfirmed` meldet eine gesendete Änderung, deren Wirkung noch nicht beobachtet ist.

Ein Ziel für Secret- oder Zertifikatsdateien außerhalb von `/dev/shm` braucht ein `tmpfs:`-Disk-Gerät. Ein eingeschränktes Projekt erlaubt es nur mit `restricted.devices.disk=allow` ohne `restricted.devices.disk.paths`. Der Reconciler liest das Projekt, bevor er die Instanz für die Änderung stoppt. Verbietet das Projekt das Gerät, meldet die Instanz `secret_mount_forbidden_by_project` und läuft unverändert weiter. Ziele unter `/dev/shm` brauchen kein Gerät. `incus-ops validate` kennt das Projekt nicht und prüft diese Einschränkung nicht.

## Identität und Kopien

Eine Instanz, die lokal umbenannt wurde, wird über UUID und vollständige Marker wiedererkannt. Nur mit `-allow-power` benennt incus-ops sie in den deklarierten Namen zurück. Dafür muss die Instanz gestoppt sein. Eine laufende Instanz bleibt unverändert.

Belegt eine andere Instanz den deklarierten Namen, bleiben beide unangetastet. incus-ops meldet einen Namenskonflikt und prüft den Namen im nächsten Durchlauf erneut.

Eine Kopie trägt dieselben Marker, aber eine andere native UUID. Die kopierten Marker machen sie nicht zum Umbenennungskandidaten. Die Abweichung blockiert Änderungen an der Kopie. Die Kopie wird weder abgeglichen noch gelöscht.

Mehrere Deklarationen derselben Identität sind ungültig. Im laufenden Betrieb werden alle betroffenen Deklarationen ausgeschlossen. Ihre Identitäten bleiben vor dem Pruning geschützt. Andere Deklarationen werden weiter angewendet. Ein zweites IncusOps-Dokument verwirft den gesamten Stand. Die strikte Prüfung mit `incus-ops validate` lehnt jede Doppeldeklaration ab.

Ist eine Zuordnung zu mehreren Incus-Objekten mehrdeutig, bleiben die betroffenen Objekte unverändert.

## Start und Betriebszustand

Ist `powerState` gleich `Running`, startet der Reconciler eine nicht laufende Instanz bei jedem Durchlauf. Ist `Stopped` gesetzt, stoppt er eine laufende Instanz. Power-Änderungen erfordern `-allow-power`.

Bei `Running` gelten `autoStart` und `autoRestart` als `true`, bei `Stopped` als `false`. Ein widersprechender Wert ist ungültig.

Bei `Unmanaged` startet der Reconciler nichts. Start beim Hochfahren des Hosts und Neustart nach einem Absturz übernimmt Incus über `boot.autostart` und `boot.autorestart`.

Eine Instanz mit Secret-Bindung trägt beide nativen Boot-Schlüssel auf `false`. Ein Unmanaged-Start mit Secret-Bindung und gesetztem `autoStart` oder `autoRestart` wird abgelehnt. Die Instanz startet der Reconciler erst, wenn alle drei Bedingungen erfüllt sind:

- Die Richtlinie für diese Revision ist vorbereitet.
- Der Broker hat die laufende Sitzung bestätigt.
- Das Material ist bestätigt.

Läuft die Instanz bereits, startet incus-ops sie nicht erneut. Ein Neustart für eine neue Secret-Version entscheidet der Broker-Bericht. Der Anspruch steht im Zustand, gebunden an Sitzung, Startlauf und Ereignis. Ein Absturz kann einen Neustart verlieren, wiederholt ihn aber nicht.

Wartezeiten nach Fehlstarts von Secret-Starts beginnen bei etwa 181 Sekunden. Sie verdoppeln sich bis 30 Minuten. Andere Fehlstarts wiederholt die Controller-Laufzeit.

Bleibt ein sauberer Stopp wirkungslos, erzwingt incus-ops den Stopp beim nächsten Durchlauf. Voraussetzungen sind `allowRestart`, Power-Freigabe, kein Unmanaged und keine Management-Rolle. Der Speicher dieses Versuchs bleibt im laufenden Prozess.

## Images und Rebuild

Ein deklariertes Disk-Image oder ein OCI-Image ist über seine Quellidentität bestimmt. Eine bereits bestätigte Fingerprint-Zuordnung verwendet incus-ops wieder, nachdem es das Zielprojekt geprüft hat. Ein gescheiterter Import meldet `image_import_unavailable`.

Der Disk-Worker erhält seine Einstellungen über `-disk-worker-pool`, `-disk-worker-network` und `-disk-worker-fingerprint`. Ohne expliziten Fingerprint liest incus-ops `volatile.base_image` der Reconciler-Instanz aus dem aktiven Stand. Ist er nicht lesbar, bleibt der Worker unkonfiguriert. Ein erlaubter Ursprung `https://github.com` erlaubt für Weiterleitungen die Hosts `release-assets.githubusercontent.com` und `objects.githubusercontent.com`.

Ein Austausch der Root-Disk erfolgt nur, wenn die Voraussetzungen erfüllt sind. Außerhalb von `incus-ops.io/v1alpha3` verlangt er zusätzlich eine Freigabe über einen Digest. Ohne Freigabe steht der Status `image_update_pending` mit `RebuildApproval`, `RebuildFrom` und `RebuildTo`. Die Freigabe trägt man mit `-approve-rebuild` ein. Sie erfordert `-apply` und `-allow-power`.

Der Digest bindet Commit, Generation, Ressourcenmarker, Desired-Hash, Rootquelle und den erwarteten Zustand.

Der Austausch setzt `instances_rebuild` der Incus-Version voraus. Das lokale OCI-Image muss zur Architektur passen. Der Autostart wird vor dem Stopp abgeschaltet. Instanz-Snapshots verhindern den Austausch.

Nach dem Austausch prüft incus-ops den Zustand `Stopped`, den OCI-Ursprung und den erwarteten Hash aus Fingerprint, UUID, Geräten, Profilen und Konfiguration. Weicht das Ergebnis ab, blockiert incus-ops die Anwendung.

Die Secret-Start-Reihenfolge beschreibt [Secret-Bereitstellung](SECRETS.md#7-start-update-revoke-reihenfolge). Die Registry-Authentifizierung für Image-Importe beschreibt [Registry-Auth für Image-Import](SECRETS.md#registry-auth-für-image-import). Inline-Image-Quellen beschreibt [MANIFESTS.md](MANIFESTS.md#inline-image-quellen).

## Entfernen aus Git

Pruning ist nur aktiv, wenn das IncusOps-Dokument `incus-ops.io/v1alpha3` verwendet und `prune` fehlt oder `true` ist. Ohne IncusOps-Dokument werden entfallene Ressourcen nicht gelöscht. Ohne Angabe gilt unter v1alpha3 für eine Instanz mit Disposable-Root und für ein StorageVolume `Delete`, sonst `Retain`.

Eine Ressource wird nur gelöscht, wenn alle Bedingungen erfüllt sind:

- Der Git-Stand ist frisch geprüft und gehört zur aktuellen Revision.
- Die Bestandsaufnahme ist vollständig.
- Die Identität fehlt in der aktuellen Deklaration.
- Der Marker des Objekts passt zur Inkarnation.
- Der Schlüssel `user.incus-ops.deletion-policy` am Objekt lautet `Delete`.
- Die native UUID bzw. der Erstellungszeitpunkt stimmt unmittelbar vor dem Löschen.
- Power-Freigabe und Anwendung sind aktiv.

Instanzen werden nur bei Disposable-Root gelöscht. Sie werden vor dem Löschen gestoppt und erhalten `boot.autostart=false`. Snapshots und Backups verhindern das Löschen. VM-Instanzen werden nicht gelöscht. Pools werden nie gelöscht. Management-Namen sind geschützt.

Ein Volume wird erst gelöscht, wenn keine Instanz es mehr nutzt (`used_by` leer).

Der Schlüssel `user.incus-ops.deletion-policy` liegt am Objekt. Jeder Anlege-, Aktualisierungs- und Übernahme-Vorgang schreibt ihn, sofern er vom Sollwert abweicht. Bis dieser Schreibvorgang gelingt, gilt der bisherige Wert. Fehlt der Schlüssel oder hat er einen anderen Wert als `Delete`, bleibt das Objekt erhalten. Ist der Schlüssel nicht lesbar, wiederholt incus-ops den Abgleich.

Ein Retain-Objekt erhält den Status `resource_retained`. Ist es nach dem Entfernen aus Git verschwunden, lautet der Status `orphaned_instance_absent` oder `orphaned_volume_absent`. Ist das nicht belegt, lautet er `retirement_unverified`.

Wird die Deklaration wieder gültig, ersetzt ihr Status den Entfallstatus. Ein Pausieren des Pruning lässt das Objekt bestehen. Wird die Deklaration vor Ende der Pause wieder gültig, entfällt der Löschgrund.

Ein Pfad, der in Git nicht lesbar ist, blockiert das Pruning. Ein fehlender Quellpfad gilt nicht als leerer Bestand. Die Prüfung erklärt den Kandidaten dann für ungültig und das Pruning unterbleibt.

## Betriebsfälle

Die folgenden Beispiele beschreiben das Verhalten des Reconcilers auf `main`.

| Situation | Ergebnis |
| --- | --- |
| Ein CPU-Limit entfällt in Git, ein Speicherlimit wurde nur in Incus gesetzt. | Beide lokalen Overrides werden entfernt. |
| Eine bestehende Ressource wird übernommen. | Die Adoption erfolgt automatisch, sofern der Modus `-plan-adoption` nicht gesetzt ist. |
| In Git wird aus `plex` die Deklaration `plex-media`. | `plex-media` ist eine neue Instanz. Für `plex` gilt die Löschrichtlinie. Bei `Delete` und aktivem Pruning kann die Root-Disk verloren gehen. |
| In Incus wird `plex` in `plex-old` umbenannt, und die Instanz ist gestoppt. | incus-ops benennt sie in `plex` zurück. Ihre Daten bleiben erhalten. Läuft sie, bleibt der Name unverändert. |
| Eine neue Instanz ohne UUID belegt `plex`, während `plex-old` existiert. | Beide Instanzen bleiben unverändert. Nach Freigabe des Namens korrigiert incus-ops die Umbenennung. |
| Eine Kopie trägt dieselben Marker wie das Original. | Die Abweichung der UUID blockiert die Kopie. Sie wird weder abgeglichen noch gelöscht. |
| Git setzt `Retain` nur auf dem Commit, der nie aktiv wurde, und entfernt danach die Deklaration. | Die letzte aktive Richtlinie ist `Delete`. Sind die Bedingungen erfüllt, wird gelöscht. |
| Git ist nicht erreichbar. Eine Instanz ist gestoppt, eine andere wurde gelöscht. | incus-ops startet die erste und legt die zweite erneut an. Pruning ruht. |
| Git ist während eines Host-Neustarts nicht erreichbar. | Der gespeicherte Stand wird geladen, aber erst nach einer erfolgreichen Git-Prüfung angewendet. |
| Incus ist nicht erreichbar. | incus-ops ruft Git weiter ab und aktualisiert den Cache. |
| Incus kehrt zurück, bevor Git wieder erreichbar ist. Der gespeicherte Kandidat B erhöht ein CPU-Limit und entfernt ein Volume. | Das CPU-Limit aus B wird übernommen. Das Volume bleibt bis zur erneuten Git-Prüfung erhalten. |
| Die Antwort auf das Anlegen geht verloren. | Ist das Objekt mit dem eigenen Marker sichtbar, übernimmt incus-ops es. Fehlt es nach Abschluss der Operationen, legt incus-ops es erneut an. |
| Eine Unmanaged-Instanz steht. | incus-ops startet sie nicht. Incus startet sie gemäß `boot.autostart` und `boot.autorestart`. |
| Eine Instanz mit Secret-Bindung steht nach einem Host-Neustart. | Sie bleibt gestoppt. Der Reconciler startet sie erst nach der Broker-Bestätigung für die aktuelle Sitzung. |
| Eine Deklaration ist ungültig. | Ihre Identität bleibt vor dem Pruning geschützt. Andere Deklarationen werden weiter angewendet. |

## Status und Beobachtung

Der Status liegt als `status.json` im Unterverzeichnis `status` des Handoff-Volumes. incus-ops schreibt ihn alle fünf Sekunden über eine temporäre Datei mit anschließendem Umbenennen. Der Lesezugriff erfolgt über ein schreibgeschütztes Mount.

Die CLI liefert den Status mit `incus-ops status`, `get`, `describe`, `diff` und `events`.

Der Prozess schreibt Ereignisse als JSON-Zeilen auf die Standardausgabe. Ein Ereignis mit `Kind: "coverage"` enthält die Abdeckung des laufenden Observers.

Ressourcenstatus verwendet die Zustände `Healthy`, `Verified`, `Unhealthy`, `Pending`, `Unknown` und `NotApplicable`. Die Anwendung meldet `appliedRevision`. Ein Drift-Grund wie `managed_fields_differ` erklärt die Abweichung.

Prometheus-Metriken tragen das Präfix `incus_ops_`:

- `reconcile_duration_seconds{outcome}`
- `reconcile_attempts_total{outcome}`
- `native_operation_duration_seconds{outcome}`
- `source_fresh`
- `source_last_verified_timestamp_seconds`
- `broker_requests_total{outcome}`
- `broker_request_duration_seconds{outcome}`

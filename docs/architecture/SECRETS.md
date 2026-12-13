# Secret Broker, Workload Identity und Init

**Target contract:** [Configuration and material delivery](CONFIGURATION-DELIVERY.md) defines the authored API. [ADR-032](../adr/032-central-material-delivery.md) centralizes provider resolution and CertMagic in the reconciler. Each broker enforces local workload access to pre-resolved material delivered over the private ConnectRPC mTLS management endpoint. The following sections preserve historical implementation and qualification notes. See the target contract for responsibility, storage and transport.

## Stand: Provider-Zugangsdaten liegen beim Reconciler

Seit dem Credential-Cutover ([#440](https://github.com/sphr2k/incus-ops/issues/440), [ADR-032](../adr/032-central-material-delivery.md)) hält ausschließlich der Reconciler die Provider-Zugangsdaten: Doppler-Tokens und lokale Secret-Dateien liegen auf Volumes, die nur er unter `/ops-credentials` einhängt. Seine Material-Authority löst Workload-Material, DNS-Tokens und Registry-Zugangsdaten selbst auf und liest Zertifikate direkt aus dem privaten CertMagic-Speicher. Der Broker besitzt kein Provider-Credential und keinen Credential-Socket mehr. Er nimmt das vom Reconciler gepushte Material entgegen, hält es nur im RAM und liefert es über die Binding-Sockets aus; ohne residentes, frisches Material schlägt ein Abruf geschlossen fehl. Ein Start wird erst freigegeben, wenn der Broker genau die für diese Inkarnation ausgegebene Generation hält.

Die folgenden Abschnitte beschreiben Provider-Auflösung, Doppler-Zugriff, Refresh-Takt und Registry-/DNS-Zugangsdaten noch aus Sicht des Brokers. Die beschriebenen Regeln (Scope des Tokens, autorisierte Keys, Projektionen, geschützte Quellen, fail-closed) gelten unverändert; ausgeführt werden sie jetzt in der Authority des Reconcilers. Wo ein Abschnitt dem widerspricht, gilt dieser Absatz.

Bestehende Deployments ziehen beim Management-Upgrade auf das Cutover-Release automatisch um: Der Upgrade-Worker hängt bei gestoppten Rollen die Provider-Credential-Volumes in den Reconciler ein, ergänzt dessen Startargument `-credentials-dir /ops-credentials`, entfernt die Volumes aus dem Broker und prüft das Ergebnis, bevor er die Rollen startet. Scheitert dieser Schritt, bleiben beide Rollen gestoppt, bis der Worker ihn erfolgreich wiederholt; einen automatischen Rückweg auf das vorherige Release gibt es nicht. Ob der Umzug möglich ist, prüft der Worker, bevor er die Rollen stoppt; ist er es nicht, läuft das bisherige Release unverändert weiter.

Voraussetzungen für den Umzug: Der Reconciler muss die Provider (etwa `api.doppler.com`) über sein Netz erreichen, was bisher nur der Broker brauchte; das prüft der Worker nicht. Deployments mit TCP-Control-Endpunkt haben ausschließlich manuelle Handoffs. Dort hängt der Operator die Provider-Credential-Volumes selbst unter `/ops-credentials/<volume>` schreibgeschützt in den Reconciler ein, ergänzt dessen Startargumente um `-credentials-dir /ops-credentials` als letztes Argument und entfernt die Volumes aus dem Broker, bevor er das Cutover-Release startet; ohne das Argument startet der neue Reconciler nicht.

Welche Datei welchem Management-Zugang dient, deklariert [ADR-040](../adr/040-management-configuration.md) mit `kind: ManagementConfiguration`: geschützte Credential-Volumes und benannte Slots für Incus-Client-Zertifikat und -Schlüssel, Git-Token und Provider-Tokens. Es ersetzt `IncusOps.spec.credentials`, `SecretProvider.spec.doppler.tokenRef` und die management-eigenen `localFile`-Provider; das Release mit ADR-040 lehnt die alte Form in Git ab und liest sie nur noch aus Journal-Snapshots älterer Releases. Bestehende Deployments ziehen in zwei GitOps-Commits um (Image-Upgrade, dann Migration auf dieselben Dateien). Die Volumes eines `ManagementConfiguration` sind als Ganzes geschützt.

## 1. Sicherheitsziele und Threat Model

Nur der Reconciler besitzt das Doppler-Credential; der Broker hält ausschließlich das ihm gepushte, bereits aufgelöste Material. Workload erhält die explizit erlaubten Werte; sie erhält keine beliebige Provider-API, keine Incus-Management-API und keine Secrets anderer Instanzen. Keine Klartext-Secret-Werte in Git, nativer Incus-Konfiguration, Launch Contracts, Logs, COSI, Journal oder persistenter Workload-Datei durch incus-ops. Environment ist bewusst kein Schutz gegen andere Prozesse desselben Users, Core Dumps, Container-Admin oder Anwendung selbst. Anwendung kann Werte absichtlich speichern oder exfiltrieren; außerhalb der Kontrolle des Injectors. Verschlüsselung des Host-Storage schützt Offline-Disk, nicht einen laufenden kompromittierten Host.

Trusted: IncusOS/Kernel/Incus Admin; Reconciler (kann Mounts zuweisen, GitOps-Identität), Broker und Administrator des Git-Repos. Untrusted gegenüber anderen Workloads: gewöhnliche unprivilegierte OCI-Container einschließlich eigener Root-Prozesse im Namespace. Kein Schutzversprechen für privileged/nested workloads, raw host mounts, Zugriff auf Incus API, kompromittierten Host oder Kernel-Bugs. Bestehende autorisierte Secret-Values in laufenden Prozessen sind nach Policy-Revocation nicht rückholbar. Workload-Identität ist eine durch Incus zugeteilte Capability, keine attestierte, portable kryptografische Identität. Eine Workload kann einen eigenen autorisierten Wert weitergeben; das kann der Broker nicht verhindern.

Wichtige Voraussetzung: gepatchtes IncusOS/Incus. Advisory CVE-2026-130786 (https://github.com/advisories/GHSA-62mw-4pw9-3hfc) beschreibt einen OCI/LXC-Konfigurationsinjektionsfehler. Installierten Build einschließlich etwaiger LTS-Backports verifizieren. Keine untrusted OCI-Images oder Eingaben auf ungepatchter Plattform zulassen; raw config, unzulässige Zeilenumbrüche und unsichere Mounts im Manifest zusätzlich sperren. Controller-Validierung ersetzt keinen Upstream-Patch.

## 2. Volumes und Capabilities

Vorgeschlagene Struktur (alle Volume-Namen reserviert; keine App kann diese in normalen Devices selbst deklarieren):

| Volume | Reconciler | Broker | Workload |
|---|---|---|---|
| ops-reconcile-private | RW | — | — |
| ops-broker-private | — | RW | — |
| ops-policy | RW | RO | — |
| ops-ack | RO | RW | — |
| ops-sockets | — | RW root | RO eigener Subpath |
| ops-init-v<digest> | Provisioning RW, danach kein RW zur Laufzeit soweit möglich | — | RO |
| ops-launch-<bindingID> | RW | — | RO eigener Contract |

Private Volumes mit UID/GID und `0700` bzw. `0600`; private Credentials per einmaligem Incus file push über vertrauenswürdigen Admin-Client oder direkt in zuvor angehängtes Volume, niemals in environment.* oder shell history. Verschlüsseltes Storage + dokumentierter Restore. `ops-policy` und `ops-ack` sind separate Kontrollkanäle, keine Workload-Zugriffsfläche. Keine Policy- oder Credential-Datei im Socket-Volume. Reconciler publiziert Policy und liest ACK; Broker erstellt als einziger die Socket-Verzeichnisse/Listener. Wrapper-Binary ohne Credentials; Launch-Contract enthält keine Secret-Werte. Bei Mount des gesamten Init-Volumes durch Workloads dürfen darin keine anderen Dateien liegen, die Autorisierung umgehen. Mount-Point-Kollisionen mit Anwendungsdateien und Parent-Symlinks ablehnen. Reservierte Pfade `/opt/incus-ops` und `/run/incus-ops` nur nach konkreter OCI Mount-Order-Prüfung; wenn /run durch Incus-tmpfs überdeckt wird, alternativen festen Pfad außerhalb /run verwenden.

Socket-Zuordnung:

```text
ops-sockets/
  b-<random-binding-id-1>/
    s.sock
  b-<random-binding-id-2>/
    s.sock
```

BindingID mindestens 128 Bit zufällig, opaque, pro Objekt-Inkarnation (bei Revocation/Wiederverwendung neue ID). Identity-Zuordnung in Journal und Broker-Policy; niemals allein Name oder IP. Short socket path (Linux AF_UNIX pathname limit beachten). Die Broker-Accept-Schleife bindet pro Listener eine unveränderliche Binding-ID in den Handler; kein client-supplied identity selector. Der Reconciler mountet exakt `ops-sockets/<id>` RO, nicht parent/root. Der Broker erzeugt Listener vor Attach/Start und bestätigt Ready. `security.shifted=true` für shared filesystem volume erlaubt laut Incus-Dokumentation idmapped mounts mehrerer isolierter Container; exakte Kernel-/ZFS-Kombination ist PoC-Gate. UID/GID-Berechtigungen explizit prüfen, Broker nicht privileged. Socket-Mode ggf. `0666` innerhalb eines exklusiven Verzeichnisses, falls unterschiedliche User-Maps keine gemeinsame GID erlauben; dies ist nur nach verifiziertem exklusiven Mount zulässig. Keine globale Socket-Exposure. Besser `0660` mit passender UID/GID wenn möglich. Verzeichnis gegen Write/Delete durch Client via RO, Scope durch Mount-Isolation. Unix-Sockets funktionieren grundsätzlich auch über RO-Mount, da Connect/Send keine Dateisystemänderung ist; konkrete Incus-Mount-Implementierung, idmap und AppArmor bleiben zu prüfen. `SO_PEERCRED` höchstens Diagnose/Defense-in-depth, nicht als eindeutige Container-Identität annehmen.

Beispiel für getrennte idmapped Mounts auf bereits angelegten OCI-Instanzen. Der Broker bindet das Volume schreibbar ein. Die Anwendung erhält ausschließlich ihr Subverzeichnis als Read-only-Mount.

```sh
incus storage volume create local ops-sockets security.shifted=true --project home
incus config device add ops-broker sockets disk pool=local source=ops-sockets path=/ops-socket --project home
# erst nachdem der Broker das Verzeichnis angelegt und s.sock gebunden hat:
incus config device add demo secrets disk pool=local source=ops-sockets/b-demo path=/ops-socket readonly=true --project home
```

`b-demo` nur Testname; Produktion random BindingID. Upstream Disk-Device-Doku bestätigt `source=myvol/sub/path`, `initial.uid/gid/mode` für automatisch angelegte Subpaths; diese Auto-Erzeugung nicht als Authenticator nutzen. Reconciler mountet nur vom Broker bereitgestellte Directory, `initial.copy` für alle Management-Volumes aus. Keine auto-generated Subpaths aus untrusted Namen. Broker öffnet Verzeichnisse FD-relativ, keine Symlink-Auflösung, verifiziert Eigentümer, nur erwartete socket inode entfernen bei Neustart; unerwartete Datei/Typ => blockieren, nicht rekursiv löschen. Bei Revocation Listener schließen, unlink, bestehende Verbindungen abbrechen und Generation vor jeder Antwort prüfen. Nach Broker-Restart bind am selben Verzeichnis (nicht Directory austauschen, sonst bind mount alter inode); App reconnect findet neuen Socket. Niemals BindingID für andere Workload wiederverwenden. Bei separaten Volumes als Fallback pro Workload Broker-RW + App-RO; Verwaltungsaufwand größer, dafür simpler Scope. Falls auch das scheitert, Architektur erneut bewerten; kein stiller Fallback auf unsichere Source-IP.

## 3. Management-Policy-Protokoll

Zwei native OCI-Prozesse brauchen keine gemeinsame API-Datenbank. Reconciler schreibt vollständiges **nicht geheimes** Policy-Bundle in `ops-policy` mittels temp file + fsync + rename + parent fsync; Broker liest RO, validiert Schema und monotone Generation, bildet Listener Set und ACK in `ops-ack`. Atomic rename innerhalb selben Dateisystems; kein In-place Update. Broker prüft regelmäßig (z.B. 2s, fsnotify optional), verarbeitet Bundle seriell. ACK bindet Policy-Hash, epoch, generation, Listener-Readiness. Reconciler startet betroffene Workload erst nach ACK der tatsächlich gewünschten Binding-ID und Generation. ACK ist nicht gleich Doppler-Verfügbarkeit; konkrete Fetch passiert bei init. Broker Readiness im Controller nur bei frischem ACK/heartbeat; veraltetes ACK wird nicht als Bereitschaft ausgegeben. Broker-Zeitstempel nicht allein für Sicherheit verwenden.

```json
{
  "version": 1,
  "epoch": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
  "generation": 12,
  "bindings": [
    {"id":"b-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","resourceId":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","project":"home","instance":"demo","provider":"doppler","env":{"API_KEY":"DEMO_API_KEY"}}
  ]
}
```

Policy enthält keine Pfade, die ein Workload kontrolliert; Broker generiert Socket-Pfad aus strict opaque ID. Keine doppelte ID/Resource-ID oder ENV-Namen, keine unbekannten Provider-Aliase. Config-Scope kommt aus Broker-Bootstrap, nicht Git. Policy publication und ACK sind Generation-gebunden, atomare Whole-Bundle-Änderung. Bei Policy-Änderungen: revoke betroffene alte Listener zuerst, bestehende Requests abbrechen, neue binden, ACK erst bei vollständiger Umsetzung. Bei Fehler kann alte unveränderte Listener-Gruppe weiter dienen, niemals widerrufene Rechte reaktivieren. Broker speichert letzte akzeptierte Generation/Hash privat (keine Werte) und kann beim Restart nur gleiches oder neueres gültiges Bundle akzeptieren; Epoch-Wechsel nur expliziter Bootstrap/Restore. Korruptes/fehlendes oder rückwärts gerichtetes Bundle -> refuse delivery, Status Failed, kein Fallback auf ältere Policy. Reconciler muss Generation und pending policy vor Publikation persistieren, damit Crash zwischen Write/ACK recoverbar bleibt. Reconciler-Restart liest Policy/ACK und Journal, nicht einfach Generation zurücksetzen. Revocation-Window solange Reconciler offline und letztes Bundle aktiv: Broker kennt Git-Änderung noch nicht. Das ist bewusst, um Boot ohne Git zu ermöglichen, nicht mit Sofort-Revocation verwechseln. Doppler-Token-Rotation/Revocation wirkt providerseitig beim nächsten Abruf. Policy-Ablauf/Lease später evaluieren; keine heimliche Dauerautorisierung nach expliziter Widerruf-Bestätigung.

`incus-ops-runtime broker run` liest vier getrennte Volumes. `--initialize-state` ist für den ersten Start mit leerem privatem State und leerem Socket-Volume bestimmt. Folgende Starts verwenden dieselbe Epoch und den bestehenden High-Water-State. Der Broker speichert je aktiver Bindung einen Prüfsummenwert und merkt sich widerrufene IDs. Er sperrt die beschreibbaren Volumes gegen einen zweiten Broker und bestätigt die Policy nach dem Aufbau der Listener. Die ACK enthält die tatsächlich bereiten Bindings und einen Heartbeat. Eine Generation gilt für eine Bindung erst mit identischer Epoch, Generation, Prüfsumme und einer frischen ACK.

Der Reconciler bereitet Policy-Bundles im Journal vor und veröffentlicht sie exklusiv in der konfigurierten Policy-Freigabe. Ein Neustart kann den identischen Bundle-Inhalt für die zuletzt akzeptierte Git-Revision erneut publizieren. Bei einer neuen Bindung erstellt der Reconciler die OCI-Instanz gestoppt und mit deaktiviertem Autostart. Das Journal sperrt den gewöhnlichen Startpfad ab Annahme der Bindung, auch nach deren Entfernung aus Git. Eine Policy-ACK bestätigt die Listener-Bereitschaft. Die Workload-Startfreigabe verlangt zusätzlich vorbereitete und überprüfte Wrapper-, Contract- und Socket-Mounts.

## 4. Workload-Protokoll

HTTP/1.1 über Unix Stream Socket, kein TCP listener. Go `net/http` mit Unix DialContext im Init. Versionierter minimaler `POST /v1/resolve` Request mit leerem JSON `{}`; keine frei wählbare Workload/Provider/Key-Liste. Handler löst ausschließlich vollständiges Environment für den Listener auf. Kein list/debug/metadata/admin Endpoint. Response:

```json
{"version":1,"bindingId":"b-0123456789abcdef0123456789abcdef","generation":12,"env":{"API_KEY":"example-placeholder"}}
```

`bindingId` im Response dient Init zur Prüfung gegen seinen Launch Contract, nicht zur Authentifizierung des Clients. Generation muss >= required generation und zur erwarteten Binding-ID passen; bei Policy-Änderung mit verändertem Mapping neue BindingID und Contract, alte Capability widerrufen. Kein Secret in Error-Body; begrenzte reason codes: `POLICY_UNAVAILABLE`, `PROVIDER_UNAVAILABLE`, `SECRET_MISSING`, `BINDING_REVOKED`, `RATE_LIMITED`, `PROTOCOL_ERROR`. HTTP 503 für temporäre Fehler, 403 widerrufen, 400 Protokoll; kein Provider-Body weiterreichen. Max request z.B. 1 KiB, response 256 KiB (zusätzlich OS argv/env limits beachten), deadlines (connect 2s, request 10s), max 4 parallel pro Binding und 16 global als Startwerte, rate limit gegen selbst verursachten Doppler-DoS. Keine Header-/Body-Logs. No-store, kein Redirect; Remote-Provider-Client ebenfalls keine Redirects zu anderen Hosts. Eine bösartige autorisierte Workload kann ihre eigenen Werte wiederholt abrufen; Broker muss andere Workloads vor Ressourcenerschöpfung schützen. Provider-Abrufe sind standardmäßig online; Doppler kann einen zeitlich begrenzten RAM-Snapshot verwenden. Kontext-Cancellation bei Revocation; Generation re-check unmittelbar vor Write, bereits ausgelieferte Bytes nicht zurückholbar.

## 5. Doppler Provider

Interface (schematisch):

```go
type Provider interface {
    Resolve(ctx context.Context, keys []string) (map[string]string, error)
}
```

Bei einem direkten Abruf bekommt der Provider ausschließlich die vom Broker validierten deduplizierten Keys. Alias `doppler` an ein Host-/Management-Deployment gebunden, read-only Service Token für genau eine Project/Config (z.B. `incus/prd`); keine Annahme eines kostenlosen Multi-Project Service-Account-Tokens. Keine Personal-/CLI-Tokens mit überbreiten Rechten. Doppler dokumentiert GET `/v3/configs/config/secrets/download` mit `format=json` und `secrets` als Liste; Scope bei Service Token implizit. Nur notwendige Keys anfordern, `include_dynamic_secrets=false`, zusätzliche Keys aus Response verwerfen, fehlende Keys fail-closed. Leere Liste niemals an Download API senden (Default lädt alle). Key-Namen mit Komma/NUL/unerlaubten Zeichen ablehnen; URL query encoding; HTTPS mit Standard trust store, feste Allowlist Endpoint. HTTP Authorization header ausschließlich im Provider. Kein Token in Git, Env der Apps, native Instance.Config, argv oder URLs. Broker liest Token-Datei beim Start; Rotation: neuen Token erzeugen, Datei atomar via Admin ersetzen, Broker reload/restart, Fetch-Test, erst dann alten Token widerrufen. Online-only baseline: kein Secret-Cache auf Disk oder zentraler Export; optionaler verschlüsselter Offline-Cache nur nach ADR-015. Provider-Fehler nur kategorisieren, keine rohen Response-/Request-Dumps, kein HTTP trace in Produktion. Kein Versprechen sicherer Zeroization in Go-GC; Werte kurzlebig halten und keine Debug-/pprof-Exposition. Provider-Interface bleibt erweiterbar, weitere Anbieter erst nach MVP.

Der Broker importiert den ESO-Doppler-Client über dessen Modulpfad. `go generate ./internal/broker` prüft die Upstream-Prüfsummen und patcht den Client mit `dave/dst` für Kontextabbruch, einen vom Broker konfigurierten HTTP-Client und ein Antwortlimit. Die gepinnte lokale Modul-Ersetzung enthält den generierten Client und die Upstream-Lizenz. Auswahl und Freigabe der Keys liegen beim Broker.

Mit `SecretProvider.spec.maxAge` lädt der Broker die gesamte deklarierte Doppler-Config beim ersten autorisierten Workload-Abruf in den RAM. Parallele Abrufe derselben Quelle teilen den laufenden Download. Der Broker wählt bei jeder Antwort die autorisierten Keys erneut aus. Ein geänderter lokaler Service-Token bindet einen neuen Snapshot. Nach Ablauf lädt erst der nächste Abruf nach; bei einem Fehler bleibt der abgelaufene Snapshot gesperrt. Antwortlimit, Revocation und Grant-Prüfung gelten auch für Cache-Treffer. Beim Entzug aller Grants für eine Quelle oder beim Broker-Neustart endet deren Cache-Lebensdauer. Bootstrap-Prüfungen fragen die erwarteten Keys weiterhin direkt online ab. [Issue #88](https://github.com/sphr2k/incus-ops/issues/88)

## 6. Init und unveränderte OCI-Images

Der Adapter liest das ursprüngliche argv vor dem Attach aus der frisch gelesenen, gestoppten OCI-Instanz. Ein geerbtes oder lokales `oci.entrypoint` aus `expanded_config` hat Vorrang. Der Adapter verwendet dieselbe Quote-Verarbeitung wie Incus 7.7. Ohne Override liest er `process.args` aus der Metadatenpartie des lokal importierten OCI-Images. Der Zugriff verwendet den Incus-Fingerprint, das konfigurierte Projekt und die vorhandene mTLS-Verbindung. Der Adapter schließt den Export nach der begrenzten Metadatenpartie.

Incus startet `/init`, `/sbin/init`, `/s6-init` und `/usr/bin/init` über seinen nativen PID-1-Pfad. Für diese Entrypoints blockiert die Launch-Ermittlung, weil ein vorgeschalteter Wrapper die PID-1-Semantik ändern würde. Bei fehlenden Metadaten oder ungültigem argv veröffentlicht der Reconciler noch keine neue Broker-Berechtigung.

Der Reconciler hält das gelesene argv strukturiert im Launch Contract fest. UID, GID, Arbeitsverzeichnis und Image-Environment bleiben in Incus unverändert. Der Controller vergleicht den gerenderten Entrypoint mit dem Live-Zustand und prüft vor dem Attach die Instanzversion.

Launch Contract (no secrets):

```json
{"version":1,"bindingId":"b-0123456789abcdef0123456789abcdef","minGeneration":12,"socket":"/ops-socket/s.sock","argv":["/usr/bin/app","--name","two words"],"expectedEnv":["API_KEY"]}
```

Der Contract wird je Workload read-only eingebunden und sein Hash im Journal festgehalten. Lege das Contract-Verzeichnis lesbar und durchsuchbar für die App-UID an, etwa Verzeichnis `0755`, Datei `0444`. Der Init-Wrapper öffnet das Elternverzeichnis für die sichere, relative Dateiöffnung. Wrapper-Pfad versioniert, aus vertrauenswürdigem Release, einmal pro Version in Init-Volume provisionieren (API file transfer durch bootstrap/temporären provisioner im Incus, nicht auf Host). Image bleibt unverändert. Kein init-Binary in PATH suchen; fester absoluter Pfad. `oci.entrypoint` auf den absoluten Binary-Pfad mit `init -contract /ops-launch/contract.json` setzen. Init selbst läuft mit dem vom OCI-Image intendierten UID/GID/CWD, keine Privilege Escalation. Read-only Binary-Mount muss executable sein; noexec/SELinux/AppArmor und Mount-Order testen. Binary möglichst statisch (`CGO_ENABLED=0` für Zielplattform sofern Abhängigkeiten), keine Shell/Libc-Abhängigkeit, amd64 zunächst. Contract beim ersten Start laden und strikte Prüfung; Socket-Verbindung mit bounded exponential jitter, Gesamtbudget 90 Sekunden; permanente Protokoll-/Bindingfehler ohne endlose Retry. SIGTERM während Wait beendet init, Signal an App nach `exec` geht nativ an Prozess; Init nicht als dauerhaft laufender Supervisor. PID1-Zombie-Reaping bleibt Verhalten der ursprünglichen App/Incus, nicht zusätzlich versprechen.

Environment aus `os.Environ()` übernehmen, erlaubte Secret-Namen gezielt ersetzen, keine doppelte Key-Einträge; erwartete Key-Menge und BindingID/Generation verifizieren; NUL in Werten ablehnen, size limit prüfen; multiline Werte als echte Strings, niemals Shell export erzeugen. Falls relative executable, Lookup anhand **beabsichtigtem** PATH; `syscall.Exec` mit argv und env, keine secret values in args; Exitcode/Signale des Prozesses nach erfolgreichem exec unverändert. Der Wrapper meldet Konfigurations- und Berechtigungsfehler mit Exitcode `78`, vorübergehende Nichtverfügbarkeit mit `75` und Fehler beim Starten der Anwendung mit `126`. Diagnosemeldungen enthalten keine Secret-Werte. Keine Datei-Injection im MVP; später Incus `tmpfs:` disk device (dokumentiert, UID/Mode test) oder app-eigenes tmpfs, nicht persistentes shared volume. Environment ist MVP; file-only Apps benötigen zunächst expliziten Folge-Milestone.

### Verifizierte Mounts auf Debian/Kairos

Der Test mit Incus 7.7, Linux 6.12 auf amd64 und einem temporären `dir`-Pool verwendete zwei getrennte User-Namespaces. Die Anwendung lief als UID/GID 4242 und erhielt Socket- und Wrapper-Volumes schreibgeschützt. Sibling-Sockets waren im Anwendungscontainer nicht erreichbar. Für das idmapped Socket-Volume schlug ein verschachteltes Mount-Ziel unter `/run` beim LXC-Start fehl. Nach dem Anlegen der Mount-Ziele über die Instance File API funktionierte das direkte Ziel `/ops-socket`. Mit einem nur durchsuchbaren Volume-Verzeichnis (Modus `0711`) scheiterte das Laden des Contracts. Das lesbare Unterverzeichnis `/ops-init/launch` behob den Fehler. [Laufzeitnachweis in #5](https://github.com/sphr2k/incus-ops/issues/5)

## 7. Start-/Update-/Revoke-Reihenfolge

Der Reconciler legt die OCI-Instanz gestoppt an und hält Incus-Autostart für gebundene Workloads deaktiviert. Er wartet auf einen frischen Broker-ACK für die aktive Git-Revision und die exakte Binding-ID. Nach einem Daemon-Neustart kommt ein neuer Start wieder über den Reconciler und diese Freigabe.

Die Startkonfiguration verweist auf drei in demselben Projekt vorbereitete Custom Volumes. Das versionierte Wrapper-Volume wird schreibgeschützt eingehängt. Das Contract-Volume ist für den Reconciler schreibbar, für die Workload ist ausschließlich ihr unveränderliches Unterverzeichnis schreibgeschützt eingehängt. Der Dateiname bleibt stabil, das Unterverzeichnis enthält Binding-ID und Contract-Hash. Der Reconciler prüft den Hash über die native Volume File API und hält ihn im Journal fest. Der Socket-Mount verweist ausschließlich auf das durch den Broker bestätigte Binding-Verzeichnis. Vor dem Start prüft der Reconciler den effektiven Entrypoint, die Mounts und die Broker-Freigabe erneut.

Änderungen an Contract oder Binding können bei einer laufenden Workload einen Neustart erfordern. Der Reconciler benötigt hierfür `--allow-power` und ein im Manifest erlaubtes `allowRestart`. Bei gewünschtem Zustand `Stopped` reicht `--allow-power`. Hot-Updates wie CPU-Limits verwenden weiterhin dieselben Ownership-Regeln. Ein wertseitiger Wechsel in Doppler wird beim nächsten echten Start frisch aufgelöst. Bei aktivem Refresh entscheidet der tatsächlich geänderte Scope: geänderte Live-Dateien werden ohne Neustart materialisiert, ein geänderter Restart-Scope (Env oder Restart-Dateien) braucht einen autorisierten Neustart. Ohne diese Freigabe meldet der Reconciler `configuration_restart_pending` und die Workload läuft mit den Werten ihres letzten Starts weiter; siehe [Configuration delivery](CONFIGURATION-DELIVERY.md#3-activation-and-ownership).

Nach Entzug der Freigabe bestätigt der Broker die neue Policy ohne das betroffene Binding. Der Reconciler stoppt eine ihm gehörende Workload mit autorisiertem Power-Management und entfernt ihre Contract- und Socket-Mounts. Der Wrapper bleibt bestehen. Ein manueller Start ohne Contract scheitert geschlossen. Die gespeicherten Contract-Versionen und Nutzdaten werden aufbewahrt. Autorisierte laufende Prozesse behalten bereits injizierte Werte, solange sie laufen. Bei Broker-Ausfall brechen neue Starts ohne Secret-Antwort ab.

Kehrt eine aufbewahrte Instanz mit SecretBinding in einer frisch verifizierten Git-Revision zurück, prüft der Reconciler ihre Ownership, den gestoppten Zustand und die entfernten Secret-Mounts. Erst danach verlässt sie den Retain-Status. Der Broker vergibt eine neue Binding-ID und bestätigt sie, bevor die Instanz starten darf.

### SecretProvider im Zielvertrag

Ein `SecretProvider` deklariert genau einen Typ `localFile` oder `doppler`. Beide liefern Eingaben für denselben typisierten Secret-Resolver. Workloads bekommen ausschließlich die Ausgaben, die ihre Referenzen auswählen und ihr Grant erlaubt.

`localFile` liest aus einem persistenten geschützten Credential-Volume, dessen Verzeichnis beim berechtigten Management-Verbraucher schreibgeschützt eingehängt ist. Provider-Keys bezeichnen einzelne Dateinamen unter diesem Verzeichnis. Der Reader weist Symlinks, Pfadflucht, andere Dateitypen und Abweichungen von der erwarteten UID, GID und den Modi ab. Sichere Vorgaben sind `0700` für das Verzeichnis und `0400` für Dateien. Normale Secret-Ausgaben können lokale Dateien direkt referenzieren oder explizit ausgewählte JSON-Felder für Templates bereitstellen.

`doppler` deklariert Projekt und Config sowie die Referenz auf einen autorisierten `localFile`-Secret-Output mit seinem lesenden Service Token. Nur der benannte Doppler-Provider darf diesen Token-Output auflösen. Der Broker prüft die Provider-Abhängigkeiten auf fehlende Referenzen und Zyklen. Provider-Werte und Tokens bleiben im geschützten Credential-Pfad und erscheinen weder in Git noch in Instanzkonfiguration, Journal oder Logs. Die ungültige oder fehlende Credential eines Providers blockiert dessen Abrufe. [Issue #75](https://github.com/sphr2k/incus-ops/issues/75)

Bei Secret-Dateien erhält OCI-Init die ausgewählten Bytes über den Workload-Socket und schreibt sie mit Modus `0400` in ein privates RAM-Dateisystem mit Anwendungs-Ownership. Ein Abruf- oder Schreibfehler blockiert den Anwendungsstart.

### Refresh und Rotation

Der periodische Refresh ist eine optionale Lifecycle-Regel der referenzierenden Instanz unter `spec.secretRefresh`. Ohne Intervall ruft Init die Werte bei jedem autorisierten Start ab. Der Refresh nutzt dieselbe Scope-, Auswertungs- und Revocation-Logik wie der Startabruf. Der Broker vergleicht ausschließlich die ausgewählten, erfolgreich gerenderten Env-Werte und Dateibytes mit der zuletzt beim Start bestätigten Ausgabe. Änderungen an ungenutzten Schlüsseln oder JSON-Feldern und Wiederholungen derselben Ausgabe lassen die Instanz laufen. Bei fehlender bestätigter Baseline meldet der Broker den unbekannten Zustand und wartet auf einen autorisierten Start. Secret-Werte und daraus ableitbare Vergleichswerte bleiben außerhalb von Journal, Status und Telemetrie.

Der Broker prüft fällige Instanzen im bestehenden Policy-Takt. Checks derselben Runde teilen bei aktiviertem `maxAge` einen erfolgreichen Doppler-Download und erneuern damit den Snapshot. Für den Startup-Nachweis autorisiert der Reconciler den konkreten Start über das private Policy-Volume. OCI-Init bestätigt die erhaltenen Werte nach der Dateiprojektion und unmittelbar vor der Prozessübergabe. Der Broker bindet den Nachweis an seine aktuelle Sitzung und hält Vergleichswerte im RAM. Nach einem Broker-Neustart ist daher ein neuer autorisierter Start für eine Baseline erforderlich.

Ein Neustart setzt `restartOnChange: true`, einen erfolgreichen Online-Abruf, eine Änderung gegenüber der bestätigten Baseline und die bestehende Lifecycle-Freigabe voraus. Der Reconciler prüft den aktuellen Grant, die Ownership und den laufenden Zielzustand erneut, bündelt parallele Änderungen und führt den Stop/Start über das Operationsjournal aus. Rootdisk und Volumes bleiben erhalten. Die Rotation gilt erst nach bestätigter Übergabe beim neuen Start als übernommen. Fehler beim Abruf oder Rendern erhalten den laufenden Prozess und seine letzte bestätigte Baseline. Neue Starts schlagen bei fehlenden erforderlichen Daten fehl. Der Reconciler markiert einen Änderungsbefund im privaten Steuerpfad vor dem journalisierten Stop als verbraucht. Der dadurch autorisierte Start kann für ein kurzes Fenster die bereits online geprüften Ausgaben derselben Bindung erhalten. [Issue #89](https://github.com/sphr2k/incus-ops/issues/89)

### Zertifikatsnachweis pro Verbraucher

`incus-ops describe certificate <name>` zeigt die akzeptierte Deklaration und den Ausstellungsstatus. Für jeden deklarierten Verbraucher nennt es außerdem Member und Aktivierungs-Scope sowie die ausgelieferte und die bestätigte Generation. Die Bestätigung gilt für die Ausgabe, die OCI-Init beim Start oder der Live-Materializer tatsächlich übernommen hat. Ein neues Zertifikat oder ein Broker-ACK allein bestätigt keine Anwendung.

Status, Diff und strikte Prüfung verwenden denselben aktuellen Nachweis. Für laufende Verbraucher muss die ausgestellte Generation sowohl ausgeliefert als auch bestätigt sein. Bei `powerState: Stopped` und `Unmanaged` bleibt der Verbraucher sichtbar, hat aber keinen verwalteten Anwendungsnachweis. Für `Stopped` bleibt die Prüfung des nativen Power-Zustands erforderlich. Nach einem Sitzungs- oder Inkarnationswechsel braucht der laufende Verbraucher einen neuen Nachweis. Der Startnachweis funktioniert auch ohne periodischen Refresh. Die Ausgabe enthält nur opake Ausstellungs-IDs und Statusmetadaten.

Beim ersten Start des Receipt-fähigen Reconcilers erfasst er vor der Reconciliation einmalig die bisher laufenden gebundenen Instanzen und Generationen, deren Ausstellung vor dem jeweiligen nativen Start gespeichert wurde. Für denselben nativen Start und unveränderten Launch-Contract kann die strikte Rollout-Prüfung konvergieren, sobald der aktuelle Broker die damals erfasste Generation wieder zustellt. Der Verbraucher bleibt mit `certificate_application_inherited_unobserved` sichtbar und erhält keine angewendete Generation. Neustart, Instanzersatz, geänderter Contract, Rotation oder fehlende aktuelle Auslieferung beenden diese Ausnahme. Echte Anwendungsbestätigungen bleiben für denselben nativen Start im privaten Journal erhalten. Nach einem Broker-Neustart muss eine frische Sitzung die aktuelle Auslieferung erneut bestätigen.

### Registry-Auth für Image-Import (Entwurf)

Der Broker löst [`Secret` mit `RegistryAuth`](MANIFESTS.md#registryauth-secret-entwurf) über dieselben `spec.keys` und `spec.extract` wie ein `Workload`-Secret auf. Er liest nur die für diese Ressource freigegebenen Schlüssel des deklarierten Providers. Die Registry-Projektion validiert genau zwei nicht leere Strings, `username` und `password`. Ungültiges JSON, fehlende Felder und überschrittene Größenlimits blockieren den Import.

Die Übergabe läuft über einen eigenen Management-Unix-Socket in einem separaten Volume, das der Broker beschreibt und der Reconciler lesend mountet. Ein Import erhält Zugang erst nach der Bestätigung seiner Policy aus der aktiven Git-Revision. Die Policy bindet Instanz, Secret, Projekt, Registry, Repository und Digest an diesen Import. Der Broker prüft die Bindung und die private Betreiber-Allowlist vor dem Doppler-Abruf und erneut vor der Antwort. Workload-Sockets geben ausschließlich die ausgewählten `Workload`-Ausgaben aus dem kompilierten Instanz-Grant frei.

Der Broker kann den Socket mit `--registry-socket-dir` und einer privaten `--registry-allowlist` aktivieren. Die Allowlist bindet Projekt, Registry und Repository an die Selektoren der beiden Provider-Projektionen. Ein Selektor ist der Hash der Projektion einschließlich Provider-Quelle und Eingabeschlüsseln. Der Broker prüft die exakte Policy-Revision vor und nach jedem Abruf. Doppler liest die beiden Registry-Ausgaben für jeden erforderlichen Pull online. Workload-Referenzen dürfen auch über einen anderen Secret-Namen nicht auf dieselben Eingabeschlüssel im selben Doppler-Config zugreifen.

Der Reconciler prüft den projektspezifischen nativen Image-Speicher und die aktuelle Broker-Freigabe auch bei Wiederverwendung. Bei einem erforderlichen Pull ruft der Reconciler die zwei Projektionen über den Management-Socket ab. Der Pull-Client hält sie im RAM und begrenzt den Abruf auf den freigegebenen OCI-Pfad. Token-Endpunkte müssen ausdrücklich konfiguriert sein. Weiterleitungen auf zusätzliche Blob-Ursprünge erhalten keine Zugangsdaten. Die Blob- und Manifest-Digests werden vor der Konvertierung geprüft. Ein OCI-Worker ohne Netzwerkgerät wandelt ausschließlich das verifizierte Layout in ein natives Split-Image um. Die gespeicherten Operationen enthalten den erwarteten nativen Fingerprint und die Incus-Operations-ID. Der Reconciler bleibt alleiniger Writer für Images und Instanzen.

Der reguläre Startpfad erhält den privaten Socket-Mount mit `--registry-socket-dir`, das lokal gepinnte Release-Image mit `--oci-worker-fingerprint` und einen beobachteten Staging-Pool mit `--oci-worker-pool`. Die Optionen `--registry-token-endpoint` und `--registry-blob-origin` begrenzen die jeweiligen zusätzlichen HTTPS-Ziele.

Der Broker löst die aktuelle Zugangsausgabe bei jedem erforderlichen externen Pull neu auf. Rotation allein löst weder einen erneuten Import noch einen Container-Neustart aus. Eine entzogene Berechtigung sperrt neue Abrufe, und eine geänderte aktive Policy entwertet ausstehende Antworten. Bei Abbruch oder Ende entfernt der Importer seine temporären Zugangsdaten. Das initiale Management-Image wird beim Bootstrap über einen bereits autorisierten Betreiberpfad importiert.


## 8. Sicherheits-PoC (Go/No-Go)

- Zwei unprivilegierte OCI-Instanzen A/B mit verschiedenen und gleichen UID/GID mappings, jeweils non-root. Broker selbst OCI, nicht Debian-Systemcontainer. Test zuerst mit fake values, keine produktiven Tokens.
- Positiv: A kann A, B kann B; RO-Mount Connect; reconnect nach Broker restart; concurrent init; stale socket cleanup; Host-Reboot; Startup ohne Git bei persistierter Policy; Doppler-Ausfall stoppt nur neue starts.
- Negativ: A kann B nicht mounten/erreichen; fremde IDs/Keys/Provider im Request, Parent-Traversal, symlink, rename, bind mount, stale FD, Policy/ACK-Manipulation, ungepatchte Release/unsafe config, Zugriff auf Incus API aus Workload; Revocation während Fetch; Reuse gleicher Workload-Namen; kein Secret in `incus config show`, logs, Journal oder Snapshot des Injector-Volumes.
- Wenn subpath/shifted Kombination scheitert: separate socket volumes testen, danach erneut ADR; keine Freigabe mit unsicherem Netzwerk-Fallback. Live Secrets bei bereits gestarteten Apps und ihre Logs/Persistenz sind separat zu prüfen; der Broker garantiert nur eigenes Verhalten.

## Offline fallback (deferred)

Jeder RAM-Snapshot setzt einen erfolgreichen Abruf in der laufenden Broker-Instanz voraus. Der PoC zum persistenten Offline-Fallback zeigte, dass ein gemeinsam wiederhergestellter Cache und Policy-Marker alte Einträge wieder zulassen können. Ein möglicher Startup-Fallback für Workload-Grants setzt eine unabhängig geschützte Policy- und Zeitreferenz, eine begrenzte TTL und eine explizite Freigabe voraus. Refresh-Neustarts und Registry-Pulls erfordern einen erfolgreichen Online-Abruf. [Issue #19](https://github.com/sphr2k/incus-ops/issues/19)

### Lokaler Broker-Control-RPC (ADR-020)

Der RPC-Modus ersetzt die beiden gemeinsamen Policy-/ACK-Volumes durch
ein eigenes Volume `ops-broker-control` unter `/ops-broker-control`.
Nur der Broker erhält Schreibzugriff auf das Verzeichnis, der Reconciler
und der temporäre Management-Upgrade-Worker erhalten es read-only. Workloads
erhalten dieses Volume niemals. Die Dateisystemberechtigung begrenzt den
Zugang zum Socket; read-only bedeutet nicht, dass die RPC-Methoden
automatisch auf Lesezugriffe beschränkt wären. Alle drei Management-Verbraucher
sind vertrauenswürdig. Der Socket hat Modus 0660; es gibt keinen TCP-Listener.

Beide Rollen verwenden das Control-Volume ausschließlich über den Unix-Socket.
ConnectRPC v2 über Unix Domain Sockets bietet genau ApplyPolicy, GetStatus,
WatchStatus, ClaimRefresh und PrepareStartup. Die generierte Protobuf-Hülle
enthält bei ApplyPolicy das unveränderte kanonische Policy-Bundle aus dem
Reconciler-Journal, damit Epoch, Generation und Hash transportunabhängig
identisch bleiben. COSI bleibt intern; es gibt keine generische State-API.
Die Watch liefert vollständige Snapshots und weckt die Reconciliation.
Start- und Revocation-Guards lesen zusätzlich frischen Status direkt.
Einen DNS-Credential-Socket gibt es nicht mehr: Der Reconciler löst DNS-Tokens selbst auf.
Registry-Credentials verwenden weiterhin ihr eigenes Management-Volume.
Der Broker autorisiert beide Credential-Sockets gegen die aktive RPC-Policy.
DNS-Tokens und Registry-Credentials laufen über ihre jeweiligen Sockets
mit Modus 0600.
Der Broker persistiert akzeptiertes Bundle, High-Water-Mark, Binding-Fingerprints
und retired IDs atomar in seinem privaten State. Readiness und Broker-Session
werden nicht aus diesem Checkpoint übernommen.

Startup-Intents sind an die laufende Broker-Session gebunden. Refresh-Claims
werden mit einer stabilen ID im privaten Reconciler-Journal reserviert und
vor der nativen Power-Operation dauerhaft konsumiert. Ein Crash vor
der Power-Operation kann den Restart verlieren, erlaubt aber keinen
erneuten Restart allein aufgrund desselben Events. Der vorhandene
Operationsjournal-Pfad übernimmt die Recovery bereits eingeleiteter
nativer Operationen. Die Werte, Baselines und Kandidaten bleiben im Broker-RAM.

Neue Installationen verwenden den Unix-Socket. Bestehende Dateimodus-
Installationen benötigen vor dem regulären Upgrade eine einmalige Migration
des privaten Broker-State.
Siehe [Operations](OPERATIONS.md#broker-control-rpc-migration).

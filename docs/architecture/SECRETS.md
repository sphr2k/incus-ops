# Secret Broker, Workload Identity und Init

**Target contract:** [Configuration and material delivery](CONFIGURATION-DELIVERY.md) defines the authored API. [ADR-032](../adr/032-central-material-delivery.md) centralizes provider resolution and CertMagic in the reconciler. Each broker enforces local workload access to pre-resolved material delivered over the private ConnectRPC mTLS management endpoint. The following sections preserve historical implementation and qualification notes. See the target contract for responsibility, storage and transport.

## Stand: Provider-Zugangsdaten liegen beim Reconciler

Seit dem Credential-Cutover ([#440](https://github.com/sphr2k/incus-ops/issues/440), [ADR-032](../adr/032-central-material-delivery.md)) hält ausschließlich der Reconciler die Provider-Zugangsdaten: Doppler-Tokens und lokale Secret-Dateien liegen auf Volumes, die nur er unter `/ops-credentials` einhängt. Seine Material-Authority löst Workload-Material, DNS-Tokens und Registry-Zugangsdaten selbst auf und liest Zertifikate direkt aus dem privaten CertMagic-Speicher. Der Broker besitzt kein Provider-Credential und keinen Credential-Socket mehr. Er nimmt das vom Reconciler gepushte Material entgegen, hält es nur im RAM und liefert es über die Binding-Sockets aus; ohne residentes, frisches Material schlägt ein Abruf geschlossen fehl. Ein Start wird erst freigegeben, wenn der Broker genau die für diese Inkarnation ausgegebene Generation hält.

Der [Management-Handoff](OPERATIONS.md#broker-control-rpc-migration) übernimmt bestehende Installationen. Der Reconciler muss die deklarierten Provider über sein Netz erreichen.

Die Management-Zugangsdaten sind Bootstrap-Eingabe außerhalb des Sollzustands ([ADR-044](../adr/044-management-credentials-bootstrap-input.md)). Sie liegen im festen Volume `ops-credentials` mit `incus-client.crt`, `incus-client.key`, optional `git-token` und `providers/<provider>` je Doppler-Provider. Nur der Reconciler mountet es, schreibgeschützt. Kein Manifest deklariert sie; `kind: ManagementConfiguration` (ADR-040) wird nicht eingeführt. `incusops_bootstrap` legt das Volume an, `incusops_credentials` (OpenTofu) füllt es. Das Vorbereitungs-Release übernimmt bestehende Deployments: Der Handoff kopiert die Dateien aus den alten Volumes in dieses Layout und stellt den Reconciler um. Die Altformen `IncusOps.spec.credentials` und `doppler.tokenRef` sind danach Migrationsquelle und entfallen im Breaking-Release. Jeder `ops-`-Volume ist geschützt.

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
| ops-sockets | — | RW root | RO eigener Subpath |
| ops-init-v<digest> | Provisioning RW, danach kein RW zur Laufzeit soweit möglich | — | RO |
| ops-launch-<bindingID> | RW | — | RO eigener Contract |

Private Volumes mit UID/GID und `0700` bzw. `0600`; private Credentials per einmaligem Incus file push über vertrauenswürdigen Admin-Client oder direkt in zuvor angehängtes Volume, niemals in environment.* oder shell history. Verschlüsseltes Storage + dokumentierter Restore. Der Managementkanal ist pro Broker über mTLS authentifiziert und für Workloads nicht zugänglich. Keine Policy- oder Credential-Datei im Socket-Volume. Reconciler publiziert Policy und liest ACK; Broker erstellt als einziger die Socket-Verzeichnisse/Listener. Wrapper-Binary ohne Credentials; Launch-Contract enthält keine Secret-Werte. Bei Mount des gesamten Init-Volumes durch Workloads dürfen darin keine anderen Dateien liegen, die Autorisierung umgehen. Mount-Point-Kollisionen mit Anwendungsdateien und Parent-Symlinks ablehnen. Reservierte Pfade `/opt/incus-ops` und `/run/incus-ops` nur nach konkreter OCI Mount-Order-Prüfung; wenn /run durch Incus-tmpfs überdeckt wird, alternativen festen Pfad außerhalb /run verwenden.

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

Der Reconciler bereitet das vollständige, nicht geheime Policy-Bundle im
privaten Journal vor und veröffentlicht es über ConnectRPC beim zuständigen
Broker. Der Broker validiert Deployment, Member, Epoch, Generation und Hash.
Er widerruft geänderte Bindungen, baut die berechtigten Listener auf und
bestätigt die Policy in seinem aktuellen Sitzungsstatus. Er speichert die
akzeptierte Generation, Bindungen und Widerrufe atomar im privaten State.
Der Sitzungsstatus und gepushte Werte liegen im RAM.

Nach einem Reconciler-Neustart kann derselbe kanonische Inhalt erneut
publiziert werden. Nach einem Broker-Neustart braucht der Reconciler einen
frischen ACK und muss fehlendes Material erneut zustellen. Zum Start einer
gebundenen Instanz verlangt er außerdem die passende Materialgeneration für
die aktuelle Inkarnation und überprüft Wrapper, Contract und Socket-Mount.
Bei einer neuen Bindung erstellt er die Instanz gestoppt und mit
deaktiviertem Autostart. Das Journal sperrt den gewöhnlichen Startpfad ab
Annahme der Bindung, auch nach deren Entfernung aus Git.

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

Bei einem direkten Abruf bekommt der Provider ausschließlich die von der Material-Authority validierten deduplizierten Keys. Alias `doppler` an ein Host-/Management-Deployment gebunden, read-only Service Token für genau eine Project/Config (z.B. `incus/prd`); keine Annahme eines kostenlosen Multi-Project Service-Account-Tokens. Keine Personal-/CLI-Tokens mit überbreiten Rechten. Doppler dokumentiert GET `/v3/configs/config/secrets/download` mit `format=json` und `secrets` als Liste; Scope bei Service Token implizit. Nur notwendige Keys anfordern, `include_dynamic_secrets=false`, zusätzliche Keys aus Response verwerfen, fehlende Keys fail-closed. Leere Liste niemals an Download API senden (Default lädt alle). Key-Namen mit Komma/NUL/unerlaubten Zeichen ablehnen; URL query encoding; HTTPS mit Standard trust store, feste Allowlist Endpoint. HTTP Authorization header ausschließlich im Provider. Kein Token in Git, Env der Apps, native Instance.Config, argv oder URLs. Die Material-Authority liest den für die Quelle autorisierten Token aus der privaten Credential-Datei. Online-only baseline: kein Secret-Cache auf Disk oder zentraler Export; optionaler verschlüsselter Offline-Cache nur nach ADR-015. Provider-Fehler nur kategorisieren, keine rohen Response-/Request-Dumps, kein HTTP trace in Produktion. Kein Versprechen sicherer Zeroization in Go-GC; Werte kurzlebig halten und keine Debug-/pprof-Exposition. Provider-Interface bleibt erweiterbar, weitere Anbieter erst nach MVP.

Die Material-Authority importiert den ESO-Doppler-Client über dessen Modulpfad. `go generate ./internal/material` prüft die Upstream-Prüfsummen und patcht den Client mit `dave/dst` für Kontextabbruch, einen lokal konfigurierten HTTP-Client und ein Antwortlimit. Die gepinnte lokale Modul-Ersetzung enthält den generierten Client und die Upstream-Lizenz. Auswahl und Freigabe der Keys liegen beim Reconciler.

`SecretProvider.spec.maxAge` begrenzt die Wiederverwendung privater
Provider-Werte im RAM des Reconcilers. Die Authority bündelt parallele
Abrufe derselben Quelle und fordert nur die für sie benötigten Schlüssel an.
Ein Wechsel des Service-Tokens trennt die Daten der alten und der neuen
Quelle. Abgelaufene Werte erfüllen die aktuelle Materialanforderung nicht.
[Issue #88](https://github.com/sphr2k/incus-ops/issues/88)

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

`localFile` liest aus einem persistenten geschützten Credential-Volume, dessen Verzeichnis beim berechtigten Management-Verbraucher schreibgeschützt eingehängt ist. Provider-Keys bezeichnen einzelne Dateinamen unter diesem Verzeichnis. Der Reader weist Symlinks, Pfadflucht, andere Dateitypen und Abweichungen von der erwarteten UID, GID und den Modi ab. Sichere Vorgaben sind `0700` für das Verzeichnis und `0400` für Dateien. Normale Secret-Ausgaben können lokale Dateien direkt referenzieren oder explizit ausgewählte JSON-Felder für Templates bereitstellen. In der Vorbereitungs-Release-Generation ist `localFile` nur noch die Altform der Management-Zugangsdaten auf `ops-`-Volumes; kein anderer Verweis darf sie nutzen.

`doppler` deklariert Projekt und Config. Sein lesender Service Token liegt als `providers/<provider>` im festen Credential-Layout. Der Reconciler liest ihn bei jedem Abruf neu, und nur der benannte Doppler-Provider darf ihn auflösen. Eine Referenz `doppler.tokenRef` ist Altform und wirkt nur als Migrationsquelle. Der Reconciler prüft die Provider-Abhängigkeiten auf fehlende Referenzen und Zyklen. Provider-Werte und Tokens bleiben im geschützten Credential-Pfad und erscheinen weder in Git noch in Instanzkonfiguration, Journal oder Logs. Die ungültige oder fehlende Credential eines Providers blockiert dessen Abrufe. [Issue #75](https://github.com/sphr2k/incus-ops/issues/75)

Bei Secret-Dateien erhält OCI-Init die ausgewählten Bytes über den Workload-Socket und schreibt sie mit Modus `0400` in ein privates RAM-Dateisystem mit Anwendungs-Ownership. Ein Abruf- oder Schreibfehler blockiert den Anwendungsstart.

### Refresh und Rotation

Der periodische Refresh ist eine optionale Lifecycle-Regel der referenzierenden Instanz unter `spec.secretRefresh`. Ohne Intervall ruft Init die Werte bei jedem autorisierten Start ab. Der Refresh nutzt dieselbe Scope-, Auswertungs- und Revocation-Logik wie der Startabruf. Der Broker vergleicht ausschließlich die ausgewählten, erfolgreich gerenderten Env-Werte und Dateibytes mit der zuletzt beim Start bestätigten Ausgabe. Änderungen an ungenutzten Schlüsseln oder JSON-Feldern und Wiederholungen derselben Ausgabe lassen die Instanz laufen. Bei fehlender bestätigter Baseline meldet der Broker den unbekannten Zustand und wartet auf einen autorisierten Start. Secret-Werte und daraus ableitbare Vergleichswerte bleiben außerhalb von Journal, Status und Telemetrie.

Die Material-Authority erneuert fällige Ausgaben und stellt sie per ConnectRPC zu. Der Broker vergleicht die gelieferten Ausgaben mit der bestätigten Baseline. Für den Startup-Nachweis autorisiert der Reconciler den konkreten Start in der aktuellen Broker-Sitzung. OCI-Init bestätigt die erhaltenen Werte nach der Dateiprojektion und unmittelbar vor der Prozessübergabe. Der Broker bindet den Nachweis an seine aktuelle Sitzung und hält Vergleichswerte im RAM. Nach einem Broker-Neustart ist daher ein neuer autorisierter Start für eine Baseline erforderlich.

Ein Neustart setzt `restartOnChange: true`, einen erfolgreichen Online-Abruf, eine Änderung gegenüber der bestätigten Baseline und die bestehende Lifecycle-Freigabe voraus. Der Reconciler prüft den aktuellen Grant, die Ownership und den laufenden Zielzustand erneut, bündelt parallele Änderungen und führt den Stop/Start über das Operationsjournal aus. Rootdisk und Volumes bleiben erhalten. Die Rotation gilt erst nach bestätigter Übergabe beim neuen Start als übernommen.

Ein laufender Workload ohne bestätigten Start in der aktuellen Broker-Sitzung, etwa nach einem Broker-Neustart, bei verlorener Startbestätigung oder nach einer Rotation, deren Start nicht bestätigt wurde, wird nach der Startfrist seines aktuellen Laufs einmal autorisiert neu gestartet. Voraussetzung ist ein Restart-Scope und die bestehende Neustartfreigabe; ohne sie meldet der Reconciler `configuration_restart_pending`. Live-Dateien werden ohne Neustart erneut materialisiert und bestätigt, und diese Bestätigung gilt für den laufenden Lauf. Ein Ausfall des Providers ist kein Grund für einen Neustart. Wiederholte Versuche ohne bestätigten Start wachsen ab der Startfrist bis zu einer Obergrenze. Die Wartezeit liegt nur im Speicher des Reconcilers. Ein Reconciler-Neustart kann deshalb einen zusätzlichen autorisierten Neustart auslösen, den ADR-043 zulässt. Eine fehlgeschlagene Vorbereitung nimmt nur ihre eigene Startbestätigung zurück. Fehler beim Abruf oder Rendern erhalten den laufenden Prozess und seine letzte bestätigte Baseline. Neue Starts schlagen bei fehlenden erforderlichen Daten fehl. Der Reconciler markiert einen Änderungsbefund im privaten Steuerpfad vor dem journalisierten Stop als verbraucht. Der dadurch autorisierte Start kann für ein kurzes Fenster die bereits online geprüften Ausgaben derselben Bindung erhalten. [Issue #89](https://github.com/sphr2k/incus-ops/issues/89)

### Zertifikatsnachweis pro Verbraucher

`incus-ops describe certificate <name>` zeigt die akzeptierte Deklaration und den Ausstellungsstatus. Für jeden deklarierten Verbraucher nennt es außerdem Member und Aktivierungs-Scope sowie die ausgelieferte und die bestätigte Generation. Die Bestätigung gilt für die Ausgabe, die OCI-Init beim Start oder der Live-Materializer tatsächlich übernommen hat. Ein neues Zertifikat oder ein Broker-ACK allein bestätigt keine Anwendung.

Status, Diff und strikte Prüfung verwenden denselben aktuellen Nachweis. Für laufende Verbraucher muss die ausgestellte Generation sowohl ausgeliefert als auch bestätigt sein. Bei `powerState: Stopped` und `Unmanaged` bleibt der Verbraucher sichtbar, hat aber keinen verwalteten Anwendungsnachweis. Für `Stopped` bleibt die Prüfung des nativen Power-Zustands erforderlich. Nach einem Sitzungs- oder Inkarnationswechsel braucht der laufende Verbraucher einen neuen Nachweis. Der Startnachweis funktioniert auch ohne periodischen Refresh. Die Ausgabe enthält nur opake Ausstellungs-IDs und Statusmetadaten.

Beim ersten Start des Receipt-fähigen Reconcilers erfasst er vor der Reconciliation einmalig die bisher laufenden gebundenen Instanzen und Generationen, deren Ausstellung vor dem jeweiligen nativen Start gespeichert wurde. Für denselben nativen Start und unveränderten Launch-Contract kann die strikte Rollout-Prüfung konvergieren, sobald der aktuelle Broker die damals erfasste Generation wieder zustellt. Der Verbraucher bleibt mit `certificate_application_inherited_unobserved` sichtbar und erhält keine angewendete Generation. Neustart, Instanzersatz, geänderter Contract, Rotation oder fehlende aktuelle Auslieferung beenden diese Ausnahme. Echte Anwendungsbestätigungen bleiben für denselben nativen Start im privaten Journal erhalten. Nach einem Broker-Neustart muss eine frische Sitzung die aktuelle Auslieferung erneut bestätigen.

<a id="registry-auth-für-image-import-entwurf"></a>

### Registry-Auth für Image-Import

Die Material-Authority des Reconcilers löst die beiden Provider-Projektionen
für einen privaten OCI-Import auf. Der Grant der aktiven Git-Revision
bindet Instanz, Secret, Projekt, Registry, Repository und Digest. Die
Autorisierung gilt auch bei Wiederverwendung eines vorhandenen Images.
Für einen externen Pull bleiben die Zugangsdaten im Reconciler. Geschützte
Registry-Quellen sind für Workload-Ausgaben gesperrt.

`--registry-token-endpoint` und `--registry-blob-origin` begrenzen zusätzliche
HTTPS-Ziele. Blob-Weiterleitungen erhalten keine Zugangsdaten. Ein OCI-Worker
ohne Netzwerkgerät konvertiert das geprüfte Layout. Sein gepinntes lokales
Image und sein Staging-Pool stehen in `--oci-worker-fingerprint` und
`--oci-worker-pool`. Die Rotation der Zugangsdaten löst keinen Import und
keinen Neustart aus. Bootstrap importiert das initiale Management-Image
über den bereits autorisierten Betreiberpfad.

## 8. Sicherheits-PoC (Go/No-Go)

- Zwei unprivilegierte OCI-Instanzen A/B mit verschiedenen und gleichen UID/GID mappings, jeweils non-root. Broker selbst OCI, nicht Debian-Systemcontainer. Test zuerst mit fake values, keine produktiven Tokens.
- Positiv: A kann A, B kann B; RO-Mount Connect; reconnect nach Broker restart; concurrent init; stale socket cleanup; Host-Reboot; Startup ohne Git bei persistierter Policy; Doppler-Ausfall stoppt nur neue starts.
- Negativ: A kann B nicht mounten/erreichen; fremde IDs/Keys/Provider im Request, Parent-Traversal, symlink, rename, bind mount, stale FD, Policy/ACK-Manipulation, ungepatchte Release/unsafe config, Zugriff auf Incus API aus Workload; Revocation während Fetch; Reuse gleicher Workload-Namen; kein Secret in `incus config show`, logs, Journal oder Snapshot des Injector-Volumes.
- Wenn subpath/shifted Kombination scheitert: separate socket volumes testen, danach erneut ADR; keine Freigabe mit unsicherem Netzwerk-Fallback. Live Secrets bei bereits gestarteten Apps und ihre Logs/Persistenz sind separat zu prüfen; der Broker garantiert nur eigenes Verhalten.

## Offline fallback (deferred)

Jeder RAM-Snapshot setzt einen erfolgreichen Abruf in der laufenden Broker-Instanz voraus. Der PoC zum persistenten Offline-Fallback zeigte, dass ein gemeinsam wiederhergestellter Cache und Policy-Marker alte Einträge wieder zulassen können. Ein möglicher Startup-Fallback für Workload-Grants setzt eine unabhängig geschützte Policy- und Zeitreferenz, eine begrenzte TTL und eine explizite Freigabe voraus. Refresh-Neustarts und Registry-Pulls erfordern einen erfolgreichen Online-Abruf. [Issue #19](https://github.com/sphr2k/incus-ops/issues/19)

### Broker-Control-RPC

ConnectRPC über die private mTLS-Verbindung gilt für Haupt- und Member-Broker.
[ADR-042](../adr/042-pinned-self-signed-broker-control.md) beschreibt die
gegenseitig gepinnten Identitäten und den Austausch öffentlicher Pins über
die authentifizierte Incus-API. Jeder private Schlüssel bleibt bei seinem
Inhaber. Der Workload-Zugriff über den lokalen, bindungsspezifischen
Unix-Socket bleibt davon getrennt.

Die Watch liefert vollständige Snapshots und weckt die Reconciliation.
Start- und Revocation-Guards lesen zusätzlich frischen Status direkt.
Startup-Intents gelten für die laufende Broker-Sitzung. Refresh-Claims
werden mit einer stabilen ID im privaten Reconciler-Journal reserviert und
vor der nativen Power-Operation dauerhaft konsumiert. Ein Crash vor
der Power-Operation kann den Restart verlieren. Nach einem Verbindungsverlust prüft der nächste Abgleich den nativen
Power-Zustand und die aktuelle Broker-Freigabe.

Für ältere Broker-Transporte gilt
[Broker-Control-RPC-Migration](OPERATIONS.md#broker-control-rpc-migration).

# Betrieb, Bootstrap, Migration und Implementierungsplan


### Single-member reconciliation on a cluster

For the proposed multi-member architecture, see the [cluster deployment contract](CLUSTER-DEPLOYMENT.md). That design does not change the limits of this recovery mode.

`incus-ops-runtime reconcile run -cluster-member <member>` opts an existing
project into single-member reconciliation on a clustered Incus server. The
pinned endpoint is any member of the cluster, and the project's instances and custom
volumes in observed pools must already be on it. Observed pools must be existing
`dir` pools. Instance and volume placement explicitly targets the member;
there is no fallback placement. Keep broker and reconciler on the same member
as the workloads that consume their local socket volumes.

This mode creates and updates only its own project. It does not mutate pools
or networks and supports no new image preparation workers or instance pruning. Root rebuilds, including
Git-driven management image handoff, are allowed for instances that already
live on the pinned member. Do not migrate managed instances between members
while reconciliation is running. Without the option, the runtime continues to
reject cluster writes.

A deployment in this mode moves to cluster mode through Git: a revision that
declares `IncusOps.spec.cluster` with this member as `standaloneMember` is a
management handoff that marks the enrolled members, stages the cluster config
and rewrites the reconciler to `-cluster-config`, with no operator step
([manifest](MANIFESTS.md#cluster-deklaration),
[contract](CLUSTER-DEPLOYMENT.md#5-transition-upgrades-and-observability)).

#### One deployment per member

Workloads on a second member run under a second, independent deployment: its
own project, controller identity, Git manifest path, reconciler, broker and
journal on that member. The two deployments share nothing but the cluster.

- Bootstrap it with `incus-ops plan bootstrap` and `incus-ops apply bootstrap`,
  both with `--cluster-member <member>` (provider
  attribute `cluster_member`) against the API address of any cluster member.
  Prefer the database leader: other members read the cluster database over
  the network, which makes inventory reads slow on a distant member. Only
  inventory reads and events use the endpoint. Writes, single reads, volume
  files and image imports go to the member's own address from the cluster
  member list, which must be reachable too. Bootstrap
  creates the roles on the member in the project OpenTofu provisioned and starts the reconciler
  with `-cluster-member`.
- Pools and networks come from OpenTofu and are referenced by name; the
  reconciler verifies them and never writes them.
- Use a separate project. Instances of another member inside the project make
  the member-scoped reconciler fail.
- Give the roles and workloads names the other deployment does not use on a
  shared network. Incus rejects a NIC with a static address when an instance of
  the same name in any project is already on that network.
- The Incus client certificate must be allowed to target members, and the
  member's API address must be reachable from the reconciler.

This is the supported way to place workloads on another member until the
member dispatcher of the [cluster deployment contract](CLUSTER-DEPLOYMENT.md)
exists.

## 1. Hardware und Installationsentscheidung

Debian mit Kairos und Incus direkt auf dem Host ist das Betriebsziel. Die ISO-Anleitung beschreibt den Build und die Anpassung mit privater Cloud-Config. Vor einer Installation vorhandene Daten sichern und den vorgesehenen Datenträger, den Netzwerkadapter und KVM für VM-Workloads prüfen. Auf dem installierten System mit einem Neustart prüfen, dass der persistente Mount für `/var/lib/incus` beim Start verfügbar ist. Erst danach produktive Instanzen anlegen. Storage Driver und Pool gehören zur privaten Host-Konfiguration. [Kairos-Installationsmedium](../../projects/kairos/README.md) · [ADR-001](../adr/001-incusos.md)

Für die Kompatibilitätsabnahme wird ein separates IncusOS-System gemäß dessen Hardware- oder VM-Anforderungen installiert. Validierte Serverversionen, Kernel, Storage Driver und API-Extensions werden pro Plattform erfasst. OS-Wartung erfolgt getrennt vom Upgrade der Managementrollen. [IncusOS-Systemanforderungen](https://linuxcontainers.org/incus-os/docs/main/getting-started/requirements/)

## 2. Bootstrap

### Zielvertrag für lokalen Bootstrap und Übergabe

`incus-ops bootstrap` läuft einmal lokal gegen eine installierte Incus-API mit vorab bestätigtem Serververtrauen. Der Sollzustand stammt aus demselben verifizierten Git-Snapshot, den der Reconciler danach liest. Bootstrap und Reconciler verwenden dieselben Ownership- und Übernahmeregeln.

#### Pflichtmanifeste

| Ressource | Voraussetzung |
|---|---|
| `IncusOps` | Genau eine Ressource mit unterschiedlichen `reconcilerRef`- und `brokerRef`-Referenzen, `brokerProviders` (die deklarierten Provider; ihre Zugangsdaten hält der Reconciler) und den Credential-Referenzen |
| `Instance` | Je eine normale OCI-Instanz für Reconciler und Broker. Bootstrap braucht beide mit `powerState: Running`, `spec.source.oci` und expliziter Rootdisk. |
| Management-Release | Beide Management-Instanzen deklarieren dieselbe öffentliche OCI-Quelle, Architektur und denselben Release-Digest. Der Release ist vor dem ersten Broker-Start abrufbar. |
| `StorageVolume` | Die Volumes der Rollen stehen im selben Snapshot. Projekt, Pools und Netze der Rollen hat OpenTofu angelegt; Bootstrap prüft sie nur. |
| `SecretProvider` und `Secret` | Alle Referenzen aus `spec.brokerProviders` lösen im selben Projekt auf. Ein Doppler-Provider hat keine weitere Abhängigkeit; sein Token liegt im festen Credential-Layout (ADR-044). |

Bootstrap bestimmt die Installationsmenge über diese Referenzen. Weitere Pools, Volumes, Images und Workloads dürfen im selben Snapshot stehen und werden nach der Übergabe vom Reconciler angewandt. Die Verzeichnisstruktur dient der Organisation der Dateien.

#### Lokale Credential-Quellen

Der erste private Git-Abruf, die eigene Incus-Identität des Reconcilers und die Runtime-Tokens der benannten Broker-Provider haben lokale, explizite Credential-Quellen. Ein Doppler-Selektor enthält Projekt, Config und Key. Diese Selektoren stehen in der lokalen Bootstrap-Konfiguration. Der `SecretProvider` im GitOps-Repo deklariert die Ziel-Config für den späteren Broker-Abruf. Bei authentifiziertem Git steht die dauerhafte Git-Token-Referenz in `IncusOps.spec.credentials`. Das gepinnte Incus-Serverzertifikat ist ein eigener lokaler Vertrauensanker.

Bootstrap verwendet die lokale, mit `doppler login` authentifizierte CLI für die ausdrücklich ausgewählten Schlüssel. Den Git-Zugang braucht es vor dem ersten Abruf. Danach überträgt es die Werte ohne Ausgabe in das feste Credential-Layout `ops-credentials` (ADR-044) und prüft die Zugänge der Rollen. Ein fehlgeschlagener Abruf erhält einen vorhandenen Credential-Eintrag und sperrt die Erstübergabe. Die menschliche CLI-Session bleibt lokal.

Bootstrap bestätigt die übernommene Revision und die Bereitschaft beider Rollen vor der Writer-Übergabe. Ein dauerhafter Checkpoint erlaubt die Fortsetzung nach einem Abbruch. Ein Retry darf keine fremden vorhandenen Ressourcen übernehmen oder einen zweiten Writer starten.

Nach der Übergabe verwaltet genau ein Reconciler das Management-Deployment und die Workloads des Projekts. Projekt, Pools, Netze, ACLs und Profile verwaltet OpenTofu ([ADR-006](../adr/006-ownership.md#amendment-2026-12-12-infrastructure-ownership-boundary)). Die dedizierte Identität des Reconcilers braucht dafür Projektrechte und Leserechte auf die referenzierte Infrastruktur. Broker und Workloads erhalten keinerlei Incus-Admin-Zugang. Auch beim Austausch des Reconcilers bleibt über Checkpoint und Übergabe genau ein Writer aktiv. Rootdisks und Retain-Volumes bleiben bei einer Unterbrechung erhalten. IncusOS verwendet ausschließlich unterstützte native APIs für Storage und Dateiübergabe. [ADR-012](../adr/012-bootstrap-auth.md) · [Implementierung und Abnahme in #75](https://github.com/sphr2k/incus-ops/issues/75)

### Veröffentlichtes Verfahren

Auf einem frisch installierten Kairos stellt `incus-ops bootstrap enroll -apply` den ersten HTTPS-Zugang her. Der Befehl nutzt Rig mit einem vorab verifizierten SSH-Hostkey und lokalem sudo-Zugriff auf den Incus-Socket. Er registriert das öffentliche Operator-Zertifikat, setzt bei Bedarf den privaten Listener und verifiziert den Zugang gegen das über SSH ausgelesene Serverzertifikat. Die verifizierte lokale Pin-Datei und das Operator-Schlüsselpaar sind Eingaben für den regulären API-Bootstrap. Auf IncusOS kommt das initiale Vertrauen aus dem Installations-Seed. [Issue #86](https://github.com/sphr2k/incus-ops/issues/86)

`incus-ops plan bootstrap` liest den verifizierten Snapshot und vergleicht ihn mit dem gepinnten Incus-Ziel. Der Plan zeigt Revision, Ressourcenscope, erwartete Änderungen, Blocker und die Ziele der bereitstehenden Credential-Dateien. Der Vergleich liest Incus und legt bei Bedarf den privaten lokalen Checkpoint an. `-o json` gibt denselben Plan strukturiert aus.

Der Plan beobachtet Incus nur lesend: Die Vorschau erhält eine reine Leseschnittstelle und schreibt nichts in Incus. Ihr einziger Schreibvorgang ist die Checkpoint-Reservierung (`reservePlan`): Ohne Checkpoint legt sie im Checkpoint-Speicher einen `PlanOnly`-Checkpoint mit neuer Controller-ID und Epoche an, damit der Plan-Digest die Identitäten bindet, die Apply verwendet. Eine spätere Vorschau ersetzt eine Reservierung, nie einen von Apply genutzten Checkpoint; einen vorhandenen Checkpoint liest die Vorschau unverändert. Die Management-Rollen plant Bootstrap mit denselben reinen Entscheidungen wie die Laufzeit (`internal/managementplan`): Eigentümer- und Identitätsvergleich, verwaltete Limits und die Normalisierung der Übergabe-Änderungen am Entrypoint. Eine Abweichung, die nur eine Management-Übergabe herstellt (Release-Image, Management-Identität, Wechsel von `-cluster-member` zu `-cluster-config`, Credential-Umzug, Rollennetz), nennt der Plan feldgenau als Blocker `management_handoff_change`; andere Abweichungen als `management_role_changed`. Eine nach der Übergabe fehlende Rolle legt Bootstrap nicht neben dem laufenden Reconciler an, sondern verweist auf das [Recovery-Runbook](../runbooks/management-recovery.md). Das Umbenennen oder Entfernen einer Management-Rolle führen weder Bootstrap noch Übergabe aus; beide nennen die Änderung als Blocker. Apply führt nur aus, solange der geprüfte Plan-Digest dem aktuellen Live-Plan entspricht und dieser keine Blocker hat.

`incus-ops apply bootstrap` verwendet dieselben Git-, TLS- und Credential-Parameter sowie `-revision` und `-plan-digest` aus dem geprüften Plan. Apply prüft vor der ersten Incus-Mutation den Git-Ref und die relevanten Live-Ressourcen erneut. Bei Abweichungen wird ein neuer Plan benötigt. Für die Wiederaufnahme bleibt dasselbe Checkpoint-Verzeichnis erhalten. Das Management-Image muss auf den Digest eines signaturgeprüften Releases zeigen.

Apply erwartet `-endpoint`, `-server-cert`, `-client-cert`, `-client-key`, `-state-dir` und je benanntem Doppler-Provider `-broker-token-file provider=/pfad/zur/datei`. Der Name ist historisch: Bootstrap stellt das Token dem Reconciler bereit, der Broker erhält kein Credential. Bootstrap prüft Projekt, Pools und die `Network`-Objekte der Management-Rollen vor deren Start lesend und meldet ein fehlendes Objekt als Blocker. Ältere Manifeste ohne `networkRef` verwenden weiterhin `-network` für ein bestehendes Netz. Der Reconciler braucht die Incus-API und Git. Der Broker prüft die Doppler-Ziel-Config über die zwei von Doppler bereitgestellten Metadatenwerte `DOPPLER_PROJECT` und `DOPPLER_CONFIG`. Der lokale Wrapper kann die Credential-Dateien mit der lokalen Doppler-CLI bereitstellen. Schlüssel und Tokens erfordern private Dateien. Das Checkpoint-Verzeichnis hat Modus `0700` und bleibt für die Wiederaufnahme erhalten. Die Pool-Übernahme mit `-approve-pool-adoption` entfällt mit [#531](https://github.com/sphr2k/incus-ops/issues/531).

Der erste Apply-Pfad startet die beiden Standardrollen aus demselben Release-Image. Für die Rollen werden Rootdisk und Bootstrap-Mounts angelegt. Zusätzliche Rollen-Mounts, Profile sowie der Rollout einer geänderten Management-Revision sind Teil der weiteren Abnahme in #75. Bei einer geänderten Rollendefinition hält der bisherige Reconciler neue Änderungen an. Apply meldet Erfolg, sobald der Reconciler die Schreibfreigabe besitzt und der Broker seine erste Policy bestätigt hat.

See the [management recovery runbook](../runbooks/management-recovery.md) for the operator sequence and checkpoint checks.

MVP: manuelles/runbook-gestütztes Bootstrap über offiziellen Incus CLI/Go Client von Mac/vertrauenswürdigem Admin; kein vierter Daemon. IncusOS kann ausschließlich über API administriert werden; Incus-Anwendung verlangt mindestens ein trusted client certificate im Install-Preseed. Admin-Zertifikat offline sicher aufbewahren. Preseed ohne Klartext-Doppler/Git-Token. Fingerprints out-of-band verifizieren; DHCP/static reservation + DNS; API nicht öffentlich exponieren. IncusOS-eigene Management API und Incus-REST-Zugriff unterscheiden. Host-TLS nicht mit Workload-Identity-PKI verwechseln.

Sequenz:

1. Auf Kairos zuerst den Incus-Daemon und seinen HTTPS-Listener im privaten Managementnetz betriebsbereit machen. Vom Admin-Client verbinden und OS- und Incus-Version, API-Extensions, Serveridentität, Pool, Netzwerk, Projektfunktionen und verfügbare Instanztypen prüfen. API und Testinstanz verifizieren. Für den Kompatibilitätsbericht die Prüfdaten ohne private Endpunkte oder Identitäten erfassen.
2. Projekt, Storage Pools, Netzwerke, ACLs und Profile mit OpenTofu (Provider `lxc/incus`) im privaten Deployment-Repository anlegen. Alle benötigten Custom Volumes müssen im gleichen effektiven Storage-Projekt erreichbar sein. Ein begrenztes Projekt enthält Management und Workloads mit getrennten privaten Volumes. Der Reconciler kann Instanzen in diesem Projekt ändern und gilt deshalb als vertrauenswürdig. Globale Projekte und Pools verwaltet der Admin. Eine Aufteilung auf mehrere Projekte setzt geprüften Zugriff auf die gemeinsam genutzten Volumes voraus.
3. Reconciler eigenes Client-Zertifikat project-scoped registrieren, server cert pin, keine unrestricted admin identity soweit möglich. Restricted Project mit blockierten privileged containers, nesting, raw LXC, host path disk, host proxy, unsafe devices, unerwünschten API devices. Benötigte USB-/VM-Netzwerkrechte ggf. separat nur per Admin freigeben. Native TLS restrictions begrenzen Project, nicht einzelne Ressourcen; keine OpenFGA-Installation im MVP. Native Scriptlet Authorization als späterer optionaler Feinschliff nach verifizierter API-Version; nicht riskieren, Admin auszusperren. Kein Incus-API-Socket in Apps. Workload-Netzwerk darf Broker/Control/Credential Mounts nicht erreichen; Host-API access zusätzlich per ACL/firewall soweit möglich, Client-TLS zwingend. Zertifikat erneuern/revoken als Admin. Management-Instanzen und -Volumes vom eigenen Source-Scope/Pruning ausnehmen, reservierte Namen und Keys reject. Root/Administrator bleibt Break-glass, GitOps-Identity trusted.
4. Release OCI-Image mit gepinntem Digest importieren; Management-OCI-Instanzen `ops-reconcile` und `ops-broker` stopped erstellen. Native OCI Support und command overrides gegen Version prüfen. Separates Privileged-Setup ist nicht nötig; keine `security.privileged`. Private credential/journal volumes und control/socket/launch volumes wie SECRETS. Wrapper-Version über vertrauenswürdigen temporären Provisioner (z.B. Management-Image als gestoppte/kurzlaufende Instanz mit RW-Init-Volume, API file push/exec falls unterstützt) verifizieren; Hash gegen Release prüfen; keine Host-Skripte. Mount-Map vor Start überprüfen. Die Incus-Startreihenfolge kann den Broker vor den Reconciler legen. ACK und Retry bleiben für die Bereitschaft maßgeblich. Den nativen Neustart der Managementrollen nach Prozessabbruch beschreibt das [Recovery-Runbook](../runbooks/management-recovery.md#recover-from-a-management-process-exit).
5. Credentials via sichere Dateiübergabe aus Admin-Client: Git readonly, TLS key+cert, server cert nur Reconciler; Doppler read-only scoped token nur Broker. Keine CLI argument values, stdout, Git, API config. Initiale leere Policy mit Epoch/Gen erzeugen; Broker privat setzt accepted generation; beide Rollen starten. Git-Zugriff validieren und read-only plan prüfen. Erster apply mit nicht sensitiven Demo-Workloads, kein Prune.
6. Break-glass: Admin kann Reconciler stoppen, Management-Config sichern/reparieren, Broker stoppen, Credential revoken. Kein Self-Management der Management-Instanzen im ersten Release. Administrator kann pausieren, Logs lesen, status exportieren; lokale Datenwege über Incus API, nicht Host-SSH.

## 3. Releases und Management-Updates

Ein Go repo, release image per platform digest, Binärhash, SBOM, dependency vulnerability scan, reproducible build flags, unit/race/fuzz tests, OCI integration in disposable Incus VM/Testhost. Pin Incus/COSI Module-Versionen; dokumentiere minimal/validierte server extensions. Nicht alle Hauptversionen automatisch unterstützen. Feature negotiation read-only, unsupported kind/field block statt silent fallback. Hosted CI nach Nutzerwahl; kein lokaler Build-Orchestrator nötig. Public source repository `incus-ops`; real deployment manifests remain private. Keine externen Zugriffe oder Produktivänderungen im Rahmen dieses Designs.

Die Management-OCI enthält `incus-ops-runtime` und das statische `incus-ops-init`. Die vorhandenen Rollen und nativen Worker behalten `/ko-app/incus-ops` als kompatiblen Einstieg in die Runtime. Der Operator-CLI bleibt außerhalb des Management-Images. Die Runtime prüft Init gegen den im gepinnten Image enthaltenen SHA-256 und veröffentlicht die Bytes in einem unveränderlichen Unterverzeichnis des bestehenden Wrapper-Volumes. Neue Bindungen mounten dieses Unterverzeichnis schreibgeschützt. Bei jedem Start prüft der Reconciler den zum Launch aufgezeichneten Wrapper-Digest.

Bestehende Launch-Records ohne Wrapper-Digest behalten `/ops-init/incus-ops` und ihren ursprünglichen Mount. Ein Management-Upgrade allein ändert den Launch-Eintrag oder den laufenden Workload daher nicht; eine neu ausgestellte Bindung verwendet den Init des aktiven Releases. Ein altes All-in-one-Release kann Launch-Records mit dem zusätzlichen Wrapper-Digest nicht lesen. Nach der ersten neuen Bindung ist ein Downgrade nur über den koordinierten Recovery-Pfad mit kompatiblem Checkpoint möglich.

Die bisher veröffentlichten Pins bleiben für den Übergang gültig. Der Split-Workflow veröffentlicht überprüfte Build-Artefakte, bewegt aber die alten Deployment-Aliasse nicht. Das reguläre Release und die automatisierte Promotion werden gemeinsam über [#162](https://github.com/sphr2k/incus-ops/issues/162) und das private Deployment-Repository eingeführt.

Für reguläre Management-Upgrades den verifizierten Release-Digest in `spec.source.oci.digest` bei beiden Management-Instanzen im selben Commit ändern und den Commit auf den verfolgten Git-Ref pushen. Der laufende Reconciler prüft Git-Historie und Management-Konfiguration, importiert das gepinnte Image und startet einen temporären Incus-Container aus dem neuen Release. Der Container hält den Übergabestand auf dem vorhandenen Bootstrap-Volume, sperrt den bisherigen Reconciler und ersetzt über die native Incus-API die Root-Dateisysteme. Ein zweiter Reconciler beginnt erst nach einem neuen Broker-ACK für die bestehende Policy. Er öffnet dasselbe Journal und übernimmt den exakt vorbereiteten Commit. Danach entfernt er den Übergabecontainer.

Derselbe Übergabeweg ändert auch die Rolleneinstellungen beider Management-Instanzen, allein oder zusammen mit einem Digest-Wechsel. Zulässig sind der Netzname in `spec.networkRef` und Schlüssel unter `spec.incus.config` mit den Präfixen `boot.` und `limits.`. Jede andere Änderung an Rollen, Credentials, Providern oder den bisherigen Rollennetzen bleibt eine Bootstrap-Eingabe und blockiert die Quelle mit `management_upgrade_blocked`. Die redaktierte Ursache steht als `source.detail` in `status.json`, als `Source detail` in `incus-ops status` und als `Detail` im Source-Event; bei einer Identitätsänderung nennt sie beide gekürzten Management-Identitäten. Vor dem Fencing prüfen Reconciler und Übergabecontainer, dass das neue Netz deklariert und aus dem Projekt nutzbar ist. Der Übergabecontainer setzt Netz und Konfiguration an der gestoppten Rolle und startet sie danach. Ohne Digest-Wechsel entfällt der Rebuild. Ein Netzwechsel unterbricht die Management-Verbindungen beider Rollen. Die Ziel-Netze und deren Projektfreigabe müssen vor dem Commit bestehen.

Setzen, ändern oder entfernen Sie `spec.metricsConsumerRef` auf einer laufenden Installation, folgt das demselben Übergabeweg, ohne Digest-Wechsel. Vor dem Fencing legt incus-ops das Volume des neuen Consumers (`ops-incus-metrics-<hash>`) als geteiltes Dateisystem mit `security.shifted=true` und dem Bootstrap-Owner an, wie Bootstrap es tut. Der Reconciler erhält dann den Schalter `-incus-metrics` und ein beschreibbares Disk-Device gleichen Namens auf `/ops-incus-metrics`; ein zuvor handgesetztes Device auf diesem Pfad wird dabei ersetzt. Beim Wechsel oder Entfernen entfernt die Übergabe Schalter und Device des alten Consumers, das alte Volume bleibt bestehen. Der schreibgeschützte Mount des Consumers selbst kommt weiter aus dem Graph. Die Übergabe nimmt keine weitere Änderung derselben Management-Ressource an.

Die Management-Identität bindet die autorierten Management-Ressourcen und den Ziel-Release, nicht die Defaults eines Releases ([ADR-039](../adr/039-authored-management-identity.md)). Kann der Übergabecontainer den gestagten Plan vor dem Fencing nicht reproduzieren, setzt er ihn mit Grund auf `aborted` und bleibt untätig. Der alte Reconciler entfernt ihn und nimmt wieder Git-Revisionen an. Eine neuere Revision ersetzt einen noch nicht gefencten Plan. Erst ab `fenced` ist ein Plan bindend. Den Grund eines abgebrochenen Plans nennt das Log des Reconcilers bei `management_upgrade_blocked`.

Beim Wechsel von `kind: Image` und `imageRef` werden die bisherigen Quellen und Architekturen in `Instance.spec.source` und `Instance.spec.incus.architecture` übernommen. Ein Reconciler mit dem alten Schema kann den neuen Snapshot nicht aktivieren. Der erste Wechsel erfordert daher einen koordinierten Betreiberwechsel auf das neue Binärprogramm und den neuen Snapshot. Der neue Reconciler kann die alten Snapshots im Journal lesen. Vor dem Betreiberwechsel den [koordinierten Checkpoint](../runbooks/management-recovery.md#capture-a-coordinated-checkpoint) sichern und neben dem Git-Snapshot auch die Management-Identität beider Rollen auf die neue Konfiguration umstellen. `incus-ops reconcile validate -management-identity` gibt den dazugehörigen Digest nach Prüfung des vollständigen Manifest-Satzes aus. Den Controller-UUID, Broker-Epoch, das Journal und die Datenvolumes übernehmen. Der reguläre Digest-Wechsel gilt ab dem ersten aktiven Snapshot im Inline-Format.


Journal, Controller-ID, Broker-Epoch, High-Water-Mark, Credentials und Laufzeit-Volumes bleiben erhalten. Während des Broker-Wechsels pausieren neue Secret-Abrufe. Laufende Workloads behalten ihre Volumes und ihren bisherigen Launch-Wrapper. Ein unterbrochener Rollenwechsel setzt vom persistenten Übergabestand fort. Inkompatible Releases oder fehlerhafte Zustands-Volumes blockieren die Übergabe. Das Verfahren setzt einen bereits upgradefähigen Reconciler voraus. Für die einmalige Umstellung älterer Installationen und für inkompatible Downgrades gilt der [manuelle Recovery-Pfad](../runbooks/management-recovery.md#roll-back-a-management-binary). IncusOS-Updates haben einen eigenen Backup- und Healthcheck-Ablauf.

### Broker-Control-RPC-Migration

Ein neues Bootstrap richtet für den Haupt-Broker denselben privaten
ConnectRPC-mTLS-Transport ein wie für zusätzliche Member-Broker. Beide
Rollen halten ihre privaten Schlüssel in ihrem eigenen State und tauschen
öffentliche Pins über die authentifizierte Incus-API aus.
[ADR-042](../adr/042-pinned-self-signed-broker-control.md)

Der reguläre Management-Handoff übernimmt eine Installation mit altem
Broker-Control-Unix-Socket. Nach dem Fencing des alten Writers liest der
Worker die letzte akzeptierte Broker-Policy und Sitzung. Er richtet den
gepinten Transport ein und verlangt dieselbe Policy aus einer frischen
mTLS-Sitzung, bevor er den Nachfolger freigibt. Die Übergabe behält privates
State-Volume, Journal, Workload-Volumes und lokale Workload-Sockets bei und
hängt den alten Management-Socket sowie den Zertifikatexport aus. Ein
fehlender oder unpassender ACK hält den Nachfolger gesperrt.

Der davor verwendete Dateitransport erfordert zuerst ein Zwischenrelease
mit `-import-policy-dir`, das die vollständige alte Policy und den privaten
High-Water-State übernimmt. Der aktuelle Broker verweigert den Dateimodus.
Ein alter Dateimodus-Bootstrap-Checkpoint kann nicht mit dem aktuellen
Bootstrap fortgesetzt werden. Recovery muss die aktuelle Generation und
alle Widerrufe erhalten. Initialisierung oder Rücksicherung eines älteren
High-Water-State sind dafür ungeeignet.

## 4. Backup und Recovery

Für Kairos das geprüfte Installationsmedium oder seine reproduzierbaren Build-Inputs, die private Cloud-Config und die Konfiguration für persistente Speicherung und Managementzugriff sichern. Auf beiden Plattformen Incus-Instanzen und Custom Volumes, die HAOS-Rootdisk, native Anwendungsbackups und einen konsistenten Management-Checkpoint getrennt sichern. Zum Checkpoint gehören Journal, Policy (im RPC-Modus im privaten Broker-Zustand), Broker-Zustand und private Credentials oder ein verifizierter Wiederbeschaffungsweg. Socket- und Wrapper-Volumes lassen sich aus aktueller Policy und geprüftem Release rekonstruieren. Offsite-Backups verschlüsseln und den Wiederherstellungsschlüssel getrennt aufbewahren. Eine IncusOS-Systembackup-Datei enthält Systemeinstellungen und Schlüssel. Die Incus-Instanzen und Custom Volumes benötigen weiterhin eigene Exporte. [IncusOS-Systembackup](https://linuxcontainers.org/incus-os/docs/main/reference/system/backup/)

Auf einem Ersatzhost zuerst die gewählte Plattform, den privaten API-Zugriff und den persistenten Storage wiederherstellen. Workload- und Management-Backups importieren und Serveridentität, Projekt und Journalbindung prüfen. Ein neuer Server-Schlüssel oder ein fehlendes Journal erfordert eine explizite Prüfung der Ownership vor der Adoption. Die Aktualität von Policy und Broker-Generation unabhängig vom Backup belegen, bevor der Broker wieder Secrets ausliefert. Den Reconciler zunächst lesend starten und Schreibzugriff erst nach geprüftem Soll- und Ist-Zustand freigeben. Aufgeräumt wird nach dem Restore nur mit expliziter Freigabe. HAOS und VPN unabhängig wiederherstellen und die Identität des Zigbee-Geräts prüfen. Restore-Zeit und den jüngsten wiederherstellbaren Datenstand in einer Übung messen. Vor einer Abschaltung des bisherigen Systems die Wiederherstellung von HAOS und der Managementrollen vollständig prüfen. [Backup-Entscheidung in ADR-013](../adr/013-backup.md)

## 5. Migration aus Kubernetes

Ziel ist Abbau, nicht Ersatz aller alten Cluster-Komponenten. Reihenfolge:

- Vorab Liste tatsächlich genutzter Apps, Persistenz, DNS/TLS/Netzwerk, CronJobs und Auth; vorhandenes Clusterinventar ist keine Nutzungsanalyse. Kein automatisches Löschen.
- Auf dem Kairos-Zielhost HAOS als VM sowie USB-Zigbee/MQTT und die lokalen Datenmigrationspfade testen. sing-box übernimmt bei Bedarf Egress, Tailscale den Managementzugriff. RIPE Atlas und DSL-Monitoring sind optional. Das Zigbee-Netz sichern und den Coordinator nur einmal aktiv betreiben.
- Migrate only necessary workloads; serverless applications, hosted CI and external services are out of scope. Inventory registry, auth, metrics and DNS dependencies separately.
- Services parallel testen (keine doppelten State-Writers), Datenkonsistenz, DNS Cutover, Restore-Übung. Kubernetes-Control-Plane/Storage erst endgültig abschalten nach explizitem Check der Nutzdaten und Rollback-Fenster. Keine produktiven Aktionen durch die Ausarbeitung dieser Spec.

## 6. Implementation and acceptance tracking
GitHub Issues are the sole actionable backlog. See ../agents/issue-tracker.md and the release epic. This document describes contracts and verification, not a second task ledger.

## 7. Testmatrix / Definition of Done

Unit: decoder strict, version dispatch, config maps/typed native serialization, dependency cycles, duplicate effective identities, key ownership cases, forbidden imperative fields, normalize/defaults, provider key filtering, launch argv/exec error, token redaction. Race/fuzz: malformed KYAML, path/UDS IDs, protocol, concurrent policy replace/revocation, environment strings. Fake Incus: async operations, 412/409, 404 vs 403, reconnect, event overflow, server normalization, write timeout before/after side effect, source force-push, missing repo, corrupt journal, concurrent newer revision. Integration real Incus/IncusOS: full matrix from SECRETS, native instance types, API extensions and permissions, profile inheritance, volume mount lifetime, reboot, R/W isolation, wrapper mount executable and ordering, lifecycle power/restart, resource ownership, unchanged Git drift correction, API no-op on identical state, unowned object conflict, delete-retain. OCI root rebuild with explicit disposable and volume preserved, snapshots blocking, image update on persistent VM blocked, reboot during transitional config. Backup restore and upgrade/downgrade test. Logs/config inspect known fake sentinel and assert not emitted by incus-ops; process environment intentionally holds values. All tests must name tested version, storage driver, kernel, architecture and auth configuration. Document actual failures and rejected alternatives; no "passed" until executed.

Proposed acceptance thresholds: after valid commit eventually converge without manual intervention; after full relist heal safe managed drift without Git change; 100 unchanged reconcile cycles produce zero native update calls; any invalid/unavailable source yields zero deletion calls; interrupted native writes yield safe convergence or explicit RecoveryRequired after fresh readback; zero foreign mutations in ownership tests; app never execs on unavailable/missing/revoked binding. Resource consumption measurement on reference host (CPU/RAM/disk/boot timing), not estimate presented as result.

Den End-to-End-Ablauf mit einer Git-Revision, nativem OCI-Start, Broker/Init und Drift-Korrektur auf dem Kairos-Zielhost in einem isolierten Testprojekt abnehmen. Die IncusOS-Kompatibilität separat auf einem tatsächlichen IncusOS-System nachweisen. Plattform, Revision und Storage Driver pro Lauf erfassen. Provider-Fixtures und echte Doppler-Requests im Nachweis kennzeichnen. [End-to-End-Abnahme](https://github.com/sphr2k/incus-ops/issues/15)

### Beobachtete Kompatibilität

| Merkmal | Debian 13 mit Kairos auf dem XPS | Separates IncusOS-Testsystem |
| --- | --- | --- |
| Geprüfter Stand | Incus `7.7`, Linux `6.12.118+deb13-amd64`, amd64, lokaler `dir`-Testpool | IncusOS Stable `202612010438`, Incus `7.7`, Linux `7.3.7-zabbly+`, amd64, ZFS. Secure Boot und vertrauenswürdiger Systemzustand wurden über die IncusOS-API bestätigt. [Plattformprüfung](https://github.com/sphr2k/incus-ops/issues/3#issuecomment-7427538613) |
| Native Instanzen | Digest-gepinnte OCI-App mit persistentem Custom Volume. Eine bestehende persistente VM wurde mit expliziter Freigabe übernommen. [OCI-Test](https://github.com/sphr2k/incus-ops/issues/15#issuecomment-7429243713) · [Adoption](https://github.com/sphr2k/incus-ops/issues/10#issuecomment-7430260431) | Native OCI-App, Debian-Systemcontainer und native VM. Eine laufende persistente Debian-VM behielt ihre Boot-ID bei Rotation, Widerruf und simuliertem Provider-Ausfall. [Instanztypen](https://github.com/sphr2k/incus-ops/issues/3#issuecomment-7427538613) · [VM-Unabhängigkeit](https://github.com/sphr2k/incus-ops/issues/15#issuecomment-7429463642) |
| mTLS und Beobachtung | Projektgebundenes mTLS, native Lifecycle-WebSocket-Events und gezielte Drift-Korrektur. Ein Abbruch der Verbindung sperrte Schreibzugriffe bis zum vollständigen Inventar. [Observer-Test](https://github.com/sphr2k/incus-ops/issues/9#issuecomment-7432037972) | Projektgebundenes mTLS trennte direkte Zugriffe und Inventar verschiedener Projekte. Die native Reconciliation korrigierte externen CPU-Drift bei unveränderter Git-Revision. [Projektgrenze](https://github.com/sphr2k/incus-ops/issues/3#issuecomment-7427538613) · [Drift-Test](https://github.com/sphr2k/incus-ops/issues/15#issuecomment-7429463642) |
| Secret-Start und Isolation | `init` startete die native OCI-App mit dem freigegebenen Wert aus einem isolierten Doppler-Scope. Die Drift-Korrektur erhielt Fremdkonfiguration und Volume-Daten. [Doppler-Abnahme](https://github.com/sphr2k/incus-ops/issues/15#issuecomment-7436646643) | Broker und App nutzten getrennte ID-Mappings und den schreibgeschützten Socket-Subpath. Die native Startkette, Rotation und Revocation wurden mit synthetischen Werten geprüft. [Isolation](https://github.com/sphr2k/incus-ops/issues/4#issuecomment-7427518691) · [Startkette](https://github.com/sphr2k/incus-ops/issues/15#issuecomment-7429463642) |
| Unveränderter Sollzustand | 100 erfolgreiche Reconcile-Durchläufe bei derselben Git-Revision. Incus erhielt keine Schreibanfrage. Das Journal erfasste keinen neuen Vorgang. [No-op-Test](https://github.com/sphr2k/incus-ops/issues/9#issuecomment-7434734052) | 100 erfolgreiche Reconcile-Durchläufe bei derselben Git-Revision. Incus erhielt keine Schreibanfrage. Das Journal erfasste keinen neuen Vorgang. [No-op-Test](https://github.com/sphr2k/incus-ops/issues/9#issuecomment-7434734052) |
| Betrieb und Recovery | Management-Upgrade auf das signierte GHCR-Image und Restore mit erhaltenen Daten. Ein eigener Test bestätigte den Restore eines aktiven synthetischen Bindings. [Betriebsabnahme](https://github.com/sphr2k/incus-ops/issues/16#issuecomment-7437005483) · [Binding-Restore](https://github.com/sphr2k/incus-ops/issues/16#issuecomment-7431683685) | Management-Upgrade auf das signierte GHCR-Image und Restore auf ZFS. Eine frisch installierte Wegwerf-VM durchlief zusätzlich System-Restore und OS-Upgrade von Stable `202612010438` auf Daily `202612042004`. [Betriebsabnahme](https://github.com/sphr2k/incus-ops/issues/16#issuecomment-7437005483) · [Volume-Restore](https://github.com/sphr2k/incus-ops/issues/16#issuecomment-7434053360) |

In Projekten mit eigenem Image-Speicher scheiterte ein ungültiger Digest auf beiden Plattformen bereits beim Import. Die korrigierte Git-Revision startete die Instanz nach einem Neustart des Reconcilers. Die laufende Test-Workload behielt ihren Prozess und die Daten. Die Rollen starteten außerdem nach einem unerwarteten Prozessabbruch mit ihrem bestehenden Zustand neu. [Image-Import](https://github.com/sphr2k/incus-ops/issues/11#issuecomment-7435454296) · [Wiederanlauf](https://github.com/sphr2k/incus-ops/issues/16#issuecomment-7435012004)

Beide geprüften Incus-Server meldeten `container_disk_shift`, `disk_volume_subpath`, `instance_oci`, `instance_oci_entrypoint`, `instances_rebuild` und `virtual-machines`. Die Tabelle gilt für die genannten Testumgebungen. Der freigegebene OCI-Root-Ersatz auf IncusOS erhielt das angehängte Volume und die Fremdkonfiguration. [Root-Ersatz](https://github.com/sphr2k/incus-ops/issues/11#issuecomment-7436646388)

## 8. Monitoring and deferred access integrations

[ADR-017](../adr/017-monitoring.md) selects VictoriaMetrics and Grafana. The [reference manifests and provisioning files](../../projects/incus-ops/examples/monitoring/README.md) use the private native metrics endpoint with a metrics-only certificate, separate retained storage and a checked-in dashboard. Verify denial of management API access, measured overhead and physical host metric availability.

### Incus-ops metrics

Reconcilers with a bootstrap-managed handoff directory check their Git source every 15 seconds by default. Other reconcilers default to one minute. Use `--poll-interval` to set the cadence explicitly.

The designated metrics consumer can scrape `GET /readyz` on the existing project metrics Unix socket. It returns one bounded source readiness sample after the reconciler verifies its current Git revision, and HTTP 503 after verification fails or the last successful verification exceeds twice the polling interval. The probe does not affect reconciliation or broker authorization.

Enable the HTTP listener with `--metrics-listen IP:PORT` on either `reconcile run` or `broker run`. The default leaves it disabled. Use an explicit loopback, RFC 1918 IPv4 or unique-local IPv6 address on the private monitoring network. Keep the listener off public ingress. The endpoint accepts `GET /metrics` and uses plain HTTP within that network. A listener bind failure reports a generic diagnostic and the role continues. Scrape failures and scraper downtime do not control readiness or writes.

| Metric suffix after `incus_ops_` | Meaning |
| --- | --- |
| `reconcile_attempts_total`, `reconcile_duration_seconds` | Counter and histogram for reconcile passes. Outcomes are `success`, `error` and `skipped`. Unverified source or missing active work is skipped. |
| `source_fresh`, `source_last_verified_timestamp_seconds` | Freshness flag and Unix time of the last successful Git verification. Time is zero until the first success. |
| `observer_connected`, `observer_resyncs_total` | Incus event stream connection flag and full inventory resync count by `success` or `error`. |
| `native_operation_duration_seconds` | Histogram of native apply attempts through postcondition verification, by `success` or `error`. |
| `broker_requests_total`, `broker_request_duration_seconds` | Counter and histogram for broker resolution, using fixed `success`, `invalid_request`, `revoked`, `rate_limited`, `secret_missing`, `provider_unavailable` and `response_error` outcomes. |

Outcome values are the only application labels. Samples carry no resource identities, endpoints, Git references, revisions, binding IDs, secret names, secret values or raw errors. The scraper can add its own target labels independently.


[ADR-018](../adr/018-oidc.md) and [ADR-019](../adr/019-mcp-portal.md) are deferred. Keep the existing certificate-based bootstrap and management recovery operational. Do not expose Incus or an unauthenticated MCP backend publicly. Validate on a disposable environment before any approved cutover.

Public issues cover generic integration and test evidence. Private host installation and actual routing/credentials/cutover belong to private deployment work; do not copy private source manifests into the public repo.

## Verify delivery

1. Run the required GitHub Actions workflows for the change. Native Incus fixtures are optional evidence and do not gate acceptance. Check the pinned server's capabilities and review the public diff for private details before pushing.
2. Before source integration, verify the required GitHub checks for the exact PR head against the current protected base. Recheck if the base advances. Squash-merge with an exact-head guard and verify the resulting merge revision.
3. For runtime changes, check behavior on the target with a [dev image](#dev-loop) first, then follow [product publication](#product-releases) and the private GitOps promotion. Verify that the signed immutable release includes the accepted source change and that the deployment pins reference the verified artifacts. Check current target health before promotion.
4. After rollout, use [exact read-only deployment status](#read-only-deployment-status) on the target, including XPS when the issue targets XPS. Match the desired Git revision, source revision, release version and actual platform digests for both management roles. Require a fresh broker policy acknowledgment, completed handoff, settled operations and the issue-specific runtime checks.
5. Stop further promotion on failed or unknown readback and use the reviewed recovery path. Record redacted evidence in the owning issue and keep private operational evidence in the deployment repository. Close after the applicable source and runtime acceptance gates pass.

## Dev loop

**The dev loop delivers an unsigned queue image and its live test result.**
Record that result and release the rollout claim to complete the dev loop.
A signed release or signed rollout is never a dev-loop deliverable or a
condition for starting a dev test, accepting its result or releasing its claim.
If a dev test depends on another change, include its commit in the queue build.

Use Run Cloud for Go tests and build from the unmerged topic. Product CI can
run in parallel. Keep the product PR open until the live test passes. Protected
product integration and signed releases follow their separate delivery path.

Link the workstation CLI from the repository root with
`ln -sf "$PWD/scripts/dev-queue" ~/scripts/dev-queue`, so it follows the
checkout. The queue keeps its configuration and state separately from the
executable.

A test run belongs to the process that started it. If that process exits
before the run finishes, for example because an agent ended its shell,
`list`, `status` and `wait` mark the run as failed. Start a test in the
foreground and report its result before you finish.

**Test.** Run the Go tests of an exact commit with `~/scripts/dev-queue test
incus-ops --owner <thread-id> --issue <number> --ref HEAD`. Pass `go test`
arguments after `--`, for example `-- -count=1 ./internal/engine/`; the default
is `-short ./...`. The command records the run in the queue, prints the outcome
with the package count and the failed packages, and exits 1 on failure. Each
run has its own sandbox and needs no build slot, so tests run beside builds and
beside each other. `logs`, `status` and `wait` take the test ID. Run it in the
background for the full suite.

1. **Register and build.** From the product topic worktree, register the
   test-ready revision with `~/scripts/dev-queue add incus-ops --repo incus-ops
   --ref HEAD --owner <thread-id> --issue <number>`. Use your full T3 thread ID.
   When you need the image, run `~/scripts/dev-queue build incus-ops
   --owner <thread-id>` in the background. This is the only way to start an
   incus-ops dev build. The agent whose command claims the slot is the
   **Build Coordinator**. The claim freezes its base and requests. If the slot
   is occupied, the command returns the active build instead. Update requests
   for later builds with `add` and remove them when you no longer need them.
2. **Follow the build.** `~/scripts/dev-queue logs incus-ops --follow` prints
   the log of the active or most recent build until it ends and exits 1 if it
   failed. Pass a build ID to read an earlier log. The build command exits 1
   on failure as well and releases the slot itself.
3. **Use the exact artifact.** The build records `sourceRevision`, `version`,
   the digest-qualified `image` and the local versioned `cli` path, and
   releases the build slot so the next build can start. Check the captured
   SHAs before using the artifact.

4. **Reserve the rollout and test.** Before changing the shared management pin,
   the Build Coordinator runs `~/scripts/dev-queue rollout-claim incus-ops
   <build-id> --owner <thread-id>`. Proceed when `claimed` is true. When
   `claimed` is false, the response identifies the current holder and rollout
   ID. Wait for that rollout with `rollout-wait` before trying to claim the
   slot again. Keep the claim from the
   protected GitOps pin through handoff and workload testing. Record the build
   ID, rollout ID and coordinator thread ID in the rollout PR. A second build
   can be prepared and published while this rollout is active.
5. **Record the results and notify.** Record live evidence in the owning issues.
   Submit one outcome per distinct `(repo, issue, revision)` from the build
   snapshot with `~/scripts/dev-queue rollout-finish incus-ops <rollout-id>
   --owner <thread-id> --result <file>`. Include deployment readback and each
   change's evidence. A passing change requires the GitOps PR and the claimed
   image digest in the live readback. For a failed or blocked rollout, record
   the resulting stable deployment state before releasing the slot. Notify
   every distinct thread in the captured requests with the build ID, digest,
   rollout PR and its live outcome or concrete blocker. Keep the product PRs
   and their acceptance records separate.

The queue builds and tests in Run Cloud itself, with the
[Python SDK](https://pypi.org/project/runcloud-sdk/). The workstation
configuration `~/.config/dev-queue/incus-ops.json` enables it:

```json
"run_cloud": {
  "registry": "ghcr.io/sphr2k/incus-ops",
  "build_paths": ["docs", "projects/incus-ops"],
  "cli": "incus-ops"
}
```

The sandbox side is `scripts/dev-build/remote.sh` from the prepared checkout,
so it comes from the base and the queued topics. The queue needs `uv`, `gh`
with `write:packages` and the Run Cloud key from `RUN_CLOUD_API_KEY` or
`keyring get runcloud api`. A project can replace Run Cloud with its own
`command` or `test_command`.

The queue restores the cache snapshot named in
`~/.config/dev-queue/incus-ops-run-cloud.json` (`snapshotId`) into a
[Run Cloud Linux sandbox](https://docs.run.cloud/sandboxes/run-sandbox) with
4 vCPU, 8 GiB RAM and Go package parallelism `-p=1`. If the file is absent,
create it with the ID of the ready `incus-ops-562-warm4` snapshot from
`snapshots.list()`. The snapshot stores `GOCACHE` at `/opt/bench/cache/build`
and `GOMODCACHE` at `/opt/bench/cache/mod`; the [cache benchmark](https://github.com/sphr2k/incus-ops/issues/562)
records its lineage. The builder archives the prepared commit to the sandbox,
runs `scripts/build-runtime-payload` for Linux ARM64 and AMD64 and
`scripts/build` for the workstation CLI, assembles the OCI index with the
layout of the released management image and pushes it as `dev-<sha7>`. It
reads the pushed index back and requires both platforms with the build's
version and source revision, then installs the CLI under
`~/.local/share/incus-ops-dev/<version>/` and checks its version. When the Go
build takes longer than 40 seconds, the cache has gone cold: the builder then
saves a new snapshot after the registry credential is removed and writes its
ID to the snapshot file, keeping the previous one as `previousSnapshotId`.

Agents sharing a build use `~/scripts/dev-queue status incus-ops <build-id>`,
`~/scripts/dev-queue wait incus-ops <build-id> --timeout 60` or `logs --follow`.
After a build wait times out, continue with the same build ID.

Whenever your work depends on another agent's Dev rollout, use
`~/scripts/dev-queue list incus-ops` to find the rollout ID for the relevant
build in `active_rollout` or `rollout_history`. If the build has no rollout
claim yet, keep checking the queue for its claim. Wait with
`~/scripts/dev-queue rollout-wait incus-ops <rollout-id> --timeout 60`, even if
you do not need a rollout claim of your own. The command returns the recorded
readback and per-change outcomes once the coordinator runs `rollout-finish`.
Exit 124 reports the current rollout and leaves the claim in place. Repeat the
wait with the same rollout ID. Exit 0 means all changes passed. Exit 1 means
at least one failed or was blocked, or there was a command error. Inspect the
relevant outcome and confirm the readback satisfies your dependency before
continuing. A green pin PR or a build artifact alone is insufficient live
evidence. Use T3 messages for coordination and the queue for rollout results.

Use `~/scripts/dev-queue describe rollout-finish` for JSON argument and schema
metadata, and `~/scripts/dev-queue schema rollout-result` for the result file
schema. `describe` without a command lists the full command surface.

## Read-only deployment status

`incus-ops status -o json` reads the versioned projection of the reconciler's accepted Git snapshot. `get <kind> [name]`, `describe <kind> <name>` and `diff <kind> <name>` use the same snapshot. The output shows redacted effective desired fields, observed configuration digests and power, applied or retained state, conditions and recovery. Diff uses the native ownership planners for Instances and StorageVolumes. Unavailable, missing and stale observations are distinct. A SecretProvider is reported from the reconciler's last read of its source: `provider_read`, pending for `provider_unavailable` or `provider_read_stale`, unhealthy for `provider_denied`. A provider nothing has read yet stays accepted as `provider_unread`. `broker.material` reports whether the reconciler delivered workload material for every binding of the acknowledged policy: `material_delivered`, pending while a provider is unavailable or a push is refused (`material_unavailable`, `material_push_blocked`), and unhealthy for a denied or missing source (`material_denied`). It counts towards the overall condition. Certificate readback separates declaration, issuance, delivery and confirmed application. For each consumer it shows the member, activation scope and opaque issuance generations. A running consumer satisfies strict verification only with fresh confirmation of the current generation. A declared stopped consumer still requires the native power postcondition. See [certificate evidence](SECRETS.md#zertifikatsnachweis-pro-verbraucher). A running Instance whose configuration comes through the broker also carries `configuration`, also while it is blocked for another reason. It holds, per activation scope (`restart`, `live`), a state with reason and two generation counters: `appliedGeneration` is what the workload has, `publishedGeneration` exceeds it while an activation is outstanding. Counters belong to the current broker session, advance whenever a scope's outputs change and carry nothing of the content.

| Scope state | Reason | Meaning |
| --- | --- | --- |
| `Applied` | `configuration_applied` | The workload confirmed its startup, or the reconciler confirmed a Live update, at the published generation. Never inferred from policy acknowledgement or material readiness |
| `Published` | `restart_due`, `live_update_due` | A newer generation is published and its activation is due |
| `RestartPending` | `configuration_restart_pending` | A newer Restart-scoped generation is published and the restart is not authorized |
| `Unconfirmed` | `secret_refresh_waiting_for_startup`, `configuration_unreported` | The workload has not confirmed what it started with |
| `Unavailable` | `secret_refresh_provider_unavailable` | The applied generation is known, but a newer one could not be checked |
| `NotDeclared` | `scope_not_declared` | The Instance has no configuration in this scope |

Without an expectation, every format carries an `overall` condition derived at read time from the most severe current condition and a fresh evaluation of the report against its own active revision and pinned digest. It is `Healthy` only when that evidence is current, evaluable and converged; anything else carries the typed reason of the blocking condition. `Healthy` is weaker than the strict `Verified` result below, which requires the exact expectation and independent live checks and replaces `overall` in strict output.

The reconciler atomically writes `status.json` into the `status/` subdirectory of its existing handoff volume. When an accepted `IncusOps.spec.statusConsumerRef` names a container, the controller mounts only that subdirectory read-only in the consumer at `/ops-deployment-status`. The current runtime must already support the declaration before Git can add it. Adding or removing the mount follows the normal configuration-file restart policy. The status directory contains only the sanitized projection. The host needs Incus support for custom-volume subpaths.

Run `incus-ops status --status-file /ops-deployment-status/status.json --endpoint … --project … --server-cert … --client-cert … --client-key … --expect-revision … --expect-digest … -o json` from the status consumer. The certificate needs view access to both role instances and the management handoff worker if present. The CLI independently re-reads both role fingerprints and last-start timestamps, checks that the worker is absent and rechecks snapshot freshness and the exact requested rollout. The response provides the observed release source commit, version, native fingerprints and verified platform digests. Promotion compares them with the immutable release record and checks any required external smoke tests.

`status.json` and `incus-ops status` are the state source. The reconciler console carries status events on stdout, which are transitions rather than state: a short-lived `authority_unavailable` event can precede a converged rollout. When the source reason is non-fresh, such as `management_upgrade_blocked`, `source.detail` carries the redacted, single-line cause (at most 512 bytes). Readers redact it again on decode. A reconciler that publishes fresh status while its candidate is blocked summarizes as `Pending` with reason `management_upgrade_blocked`: it runs and keeps the active revision. While the Git check itself fails or is not fresh, the reason is `source_unverified` and `source.detail` names the error of the failed check, even while a handoff is staged, pending or blocked; `management_upgrade_blocked` means a handoff was refused. A reconciler that is down stops publishing, and its status turns `Unknown` with `status_stale`.

Runtime diagnostics go to stderr as redacted JSON lines, separate from the status events. `incus-ops-runtime reconcile run -log-level` and `incus-ops observe --log-level` accept `debug`, `info`, `warn` or `error`; without the flag they read `INCUS_OPS_LOG_LEVEL`, and the default is `warn`. The level is a process setting and does not enter the management identity. Declare it as `IncusOps.spec.logLevel` (`debug`, `info`, `warn` or `error`): the reconciler sets `environment.INCUS_OPS_LOG_LEVEL` on its own role, its broker and every member broker and restarts a running role when the value changes. The field is not part of the management identity, so it needs no handoff. Do not declare the key in the role manifests, where every non-handoff key is a bootstrap input. Without the field, the key on a live role stays as it is, whether set by hand or by an earlier declaration; declare `warn` to return to the default. Reading the console with `incus console --show-log` drains its buffer for every other reader, so a log shipper should not read the console. A blocked handoff logs its cause once as a warning and repeats it at debug level while it persists.

An operator with existing File API privileges can use `--reconciler NAME` and the same TLS flags instead of `--status-file`. Incus 7.7 assigns the same entitlement to file reads, writes and deletes, so the automation identity uses the read-only subdirectory and instance view privileges. The consumer requires no Incus File API entitlement.

Exit codes are 0 for a successful display or verified exact rollout, 1 for an unavailable or incompatible report or failed command, 2 for invalid usage, and 3 for unverified rollout evidence. Exact mode requires both expectations. Nonzero verification results include a reason code in the JSON when the report could be read. An ordinary status read can succeed while the deployment is pending or unhealthy.

Retired Instance entries remain visible until the reconcile queue confirms project-wide native absence and, for a recorded launch, verifies that the member broker has acknowledged the current policy with its grant withdrawn. Finalization removes the stored entry from subsequent snapshots.

### Control API

The reconciler serves this read model, stored reconciliation facts, a sanitized event stream and a reconcile trigger through the authenticated [operator control API](CONTROL-API.md) ([ADR-038](../adr/038-operator-control-api.md)) once the accepted revision declares `IncusOps.spec.controlAPI`. Operators add a remote (`incus-ops remote add <name> <url> --auth-type oidc|tls`); CI verifies rollouts with a GitHub Actions workload identity and a `readonly` rule (`incus-ops status --control-url … --server-pin … --oidc-github-actions --oidc-audience … --expect-revision … --expect-digest … -o json`) instead of a self-hosted status runner. The `status.json` file readback above, `statusConsumerRef`, `--status-file` and `--reconciler` are deprecated and will be removed after deployments and CI have cut over.

## Product releases

The protected-main workflow publishes one immutable GitHub release for each
allocated product version. New releases publish their signed release record
in `ghcr.io/sphr2k/incus-ops-release:<version>`, binding the source commit to the
CLI and management OCI indices. GitHub provides the immutable release identity
and changelog, but no attached JSON or binary assets. The coordinated verifier
checks the GitHub release attestation, authenticates the exact OCI record and
verifies the relevant artifact digests and evidence. Historical releases retain
their attested GitHub assets. CLI, runtime and init
expose the built version and source revision via `--build-info`.

The first release is v0.1.0. Release publication can be enabled after verifying
the GitHub immutable-release setting and product tag protections. Enable the
separate downstream notification only after the deployment workflow accepts and
verifies these releases. The verified promotion workflow writes the CLI and
management runtime pins together, with an exact version and digest for each.
Renovate continues to update other dependencies. Existing digest pins stay
valid throughout migration. For mise-oci, configure the GitHub release's numeric version with `tag_prefix =
"v"`, a verified CLI index digest and the reviewed Cosign signer identity.

If publication is interrupted, rerun the entire protected-main workflow. An
existing draft reserves its exact version and source and takes precedence over
allocating another version. Downstream reconciliation can recover a missed
notification from the complete immutable release. See the [shared release
contract](https://github.com/sphr2k/ci/blob/main/docs/coordinated-release.md)
for verification and recovery details.

### Volume maintenance and legacy management inventory

The deployment status includes a bounded `volumeMaintenance` summary.
A collection attempt reports protected, desired, referenced and snapshotted
volumes, changed candidates, and successful native deletions.

File projection collection requires an authoritative project inventory, a
fresh accepted revision, settled management handoff, and confirmation that no
native project operations are active. Incus 7.7 has no conditional custom-volume
DELETE. The controller's reserved projection namespace requires a single writer.
Stop collection before
performing administrative changes to that namespace. If the inventory is
filtered by authorization, the controller retains the volumes.

Management volume counts report observed native references. To plan retirement
for a specific release, inventory each management pool read-only and record the
volume identity, bootstrap owner, project, native references and snapshots in
the private deployment repository. Compare the inventory with the running and
rollback releases, their handoff inputs and their backup and restore paths.
Document a replacement or retention decision for each volume and separately
approve the exact retirement scope. Unreferenced management volumes remain
protected.

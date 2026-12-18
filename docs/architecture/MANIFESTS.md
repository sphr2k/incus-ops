# Native Manifest API v1alpha1

**Agreed replacement API (not yet implemented):** [ADR-030](../adr/030-modular-control-plane.md) and [Configuration and material delivery](CONFIGURATION-DELIVERY.md) define the clean-break target. Instance.configurationRefs and Configuration replace File, Secret, SecretBinding, Instance.files, secretEnv and secretRefresh; SecretProvider and purpose-bound direct material references replace named Secret indirection in management/DNS/registry. The sections below document current implementation only, not a second supported target API. #309 owns removal of the legacy schema and examples at cutover.

Der lokale v1alpha1-Decoder prüft die Ressourcen der veröffentlichten Version. Die als Zielvertrag oder Entwurf gekennzeichneten Abschnitte beschreiben die Erweiterungen aus [#75](https://github.com/sphr2k/incus-ops/issues/75) und [#77](https://github.com/sphr2k/incus-ops/issues/77).

[Incus-Ops `Ingress`](../adr/036-unified-ingress.md) beschreibt HTTP-, TCP-, UDP- und TLS-Passthrough-Routing an einem vorhandenen Gateway-Listener. Die daraus erzeugten Routen und Policies werden über [ManifestMapping](MANIFEST-MAPPING.md) und `Configuration` zugestellt. Die [Authoring-Beispiele](../adr/examples/036-ingress-authoring.md) zeigen öffentliche und geschützte HTTP-Routen, getrennte Upstream-Credentials und Transport-Routen. [ADR-045](../adr/045-integrated-ingress-auth-and-projections.md) ([#687](https://github.com/sphr2k/incus-ops/issues/687)) ergänzt selektives Gateway-Cookie-Stripping für zustandsbehaftete Web-Apps ([#683](https://github.com/sphr2k/incus-ops/issues/683)), deklaratives `OIDC + API-Key`-Dual-Auth samt direkter Secret-Projektion ([#684](https://github.com/sphr2k/incus-ops/issues/684)), die Projektion von OIDC-Callback-URIs in die Dex-`Configuration` ([#685](https://github.com/sphr2k/incus-ops/issues/685)) sowie `dnsProviderRef` direkt am `Ingress` ([#686](https://github.com/sphr2k/incus-ops/issues/686)).

## 1. Designprinzipien

Keine eigene abstrahierende Ressourcen-DSL. Fachliche Felder möglichst in nativen Namen, Werten und Typen der Incus-API halten. Eigener Envelope und eigene Semantik sind nur für Identität, deklarativen Lifecycle, Secret-Referenzen und Ownership notwendig. Native Felder liegen unter `spec.incus`, damit native snake_case-Felder nicht mit eigenen camelCase-Feldern kollidieren. Das ist eine bewusste Änderung gegenüber den flachen historischen Beispielen; Benutzer können native Felder aus `incus config show` übernehmen, ein Importbefehl entfernt Runtime-Felder. Native API als Code-Dependency, aber keine blinde Freigabe sämtlicher Felder einer neuen Modulversion.

### Envelope

```yaml
---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "Instance",
  metadata: {
    name: "example",
    project: "home",
    labels: {
      app: "example",
    },
  },
  spec: {},
}
```

`apiVersion` vorläufiger Namensraum (kein Domainbesitz behauptet); `kind` case-sensitive. `metadata.name` native Name, keine eigenständige UIDs aus Git. `metadata.project` default aus Source-Konfiguration, keine implizite Übersetzung in Kubernetes-Namespace. `metadata.labels` und `annotations` optional, nur vom Reconciler ausgewertete Metadaten; nicht alle als Incus-Config replizieren. `metadata.uid`, `resourceVersion`, `generation`, `creationTimestamp`, `status` in Eingabedateien ablehnen. Ausgabe eines Statusdokuments darf solche Felder enthalten, ist aber keine direkt applybare Datei. `status` hat `observedRevision`, `desiredHash`, `observedHash`, `conditions` und ggf. nativen Status; keine Secret-Werte.

Identität: `(server-id, effective-project, kind, pool-if-volume, name)`. Server-ID im Bootstrap einmalig generiert; Projekt-/Pool-Namen nie aus Pfaden erraten. Nur ein Host im MVP. StorageVolume nur custom, `pool` Pflicht. Incus kann Ressourcen aus dem Default-Projekt erben; effektiven Scope über Projekt-Features feststellen. Kollidierende oder geerbte Ressourcen, deren Identität nicht eindeutig auflösbar ist, ablehnen. Verschiedene Manifeste mit identischem Schlüssel sind ein Revisionsfehler. Rename/Projektwechsel = neue Identität, kein automatisches Umbenennen oder implizites Löschen.

### Gemeinsame Spec-Felder

- `dependsOn`: explizite Objektref-Liste; `kind`, `name`, optional `project`, `pool`; harte Existenz-/Konvergenzabhängigkeit, keine implizite App-Readiness.
- `deletionPolicy`: Unter `incus-ops.io/v1alpha3` defaulten gewöhnliche disposable OCI-Instanzen auf `Delete`. Deklarierte StorageVolumes defaulten unter `incus-ops.io/v1alpha3` auf `Delete`; `Retain` muss ausdrücklich gesetzt werden, bevor die Deklaration entfällt. Ältere API-Versionen behalten den Default `Retain`, und ein ausdrückliches `Delete` wird dort abgelehnt. Legacy-Instanzen und andere persistente Ressourcen bleiben bei `Retain`, VMs und Systemcontainer sind fest Retain. Rootdisk-Delete nur manuell. Die globale Prune-Freigabe und die übrigen Sicherheitsgates bleiben Pflicht. Die wirksame Richtlinie steht als Schlüssel `user.incus-ops.deletion-policy` am Objekt; eine Änderung wirkt erst nach erfolgreicher Anwendung. Fehlt der Schlüssel, gilt kein Delete.
- `incus`: typisierter nativer payload, pro Kind erlaubte Felder. Bei Erweiterung neue Felder erst durch Schema-Review hinzufügen.
- `allowRestart` (nur Instance): explizite Erlaubnis für Cold-Updates; Default false für persistent, true für ausdrücklich disposable OCI. `RecreateRoot` erfordert Disposable und erlaubt den hierfür nötigen geplanten Stop/Start.

## 2. Ressourcen und native Typen

| Kind | Incus-API-Typen als Basis | MVP-Scope |
|---|---|---|
| Instance | `InstancesPost`, `InstancePut`, `InstanceStatePut` | P0 Create/Update/Power; OCI/System/VM, bestehende HAOS adoptieren |
| StorageVolume | `StorageVolumesPost`, `StorageVolumePut` | P0 custom filesystem (block später); unter v1alpha3 Delete standardmäßig, Retain ausdrücklich; unter älteren Versionen Retain standardmäßig, Delete abgelehnt |
| IncusOps | eigener Typ | Rollenreferenzen und Broker-Provider (keine Credentials, ADR-044) |
| File | eigener Typ | Versionierte, schreibgeschützte OCI-Dateiprojektion |
| Secret und SecretProvider | eigene Typen | Ausgewählte Workload-Ausgaben und deklarierte Provider |
| Profile | — | Von OpenTofu verwaltet, kein Manifest |
| NetworkACL | — | Von OpenTofu verwaltet, kein Manifest |
| Project, StoragePool, Network | — | Kein Manifest; OpenTofu legt sie an, Manifeste referenzieren den nativen Namen |

Die Typnamen der Volume/Profile/Network-Kandidaten basieren auf dem bisherigen ADR und sind vor Code-Freeze gegen den ausgewählten Modulpfad zu prüfen. Native Instance-Typen sind im aktuellen main geprüft: Create enthält Name, Source, Type und Start zusätzlich zu Put; Put enthält auch Restore/DiskOnly. Daher Komposition/Wrapping statt ungefiltertem Embedding. Eigene generierte Allowlist oder explizit getypte Projektion, compile-time Mapping-Tests. Schema nicht automatisch bei Library-Update verbreitern. Ein fehlendes Feld ist nicht dasselbe wie `false` oder `[]`: Pointer/Presence-Mask oder AST-Presence-Tracking erforderlich. Beim Serialisieren nach API natives `ConfigMap` und `DevicesMap` beibehalten, bei YAML durchgehend Strings für Native-Map-Werte.

### Zielvertrag für ein Projekt

Infrastruktur gehört OpenTofu: Projekt, Pools, Netze, ACLs und Profile legt das private Deployment-Repository mit dem Provider `lxc/incus` an. Die Manifeste deklarieren sie nicht; Dokumente der Arten `Project`, `StoragePool` und `Network` lehnt die Validierung ab. Manifeste referenzieren Pools und Netze über ihren nativen Namen. Der Reconciler prüft vor einem abhängigen Schreibvorgang lesend, dass sie existieren und aus dem Projekt nutzbar sind, und weicht nie auf ein anderes Objekt aus. [ADR-006](../adr/006-ownership.md#amendment-2026-12-12-infrastructure-ownership-boundary) · [#529](https://github.com/sphr2k/incus-ops/issues/529)

Das Projekt des Deployments ist das Projekt der `IncusOps`-Ressource. Projektgebundene Ressourcen ohne `metadata.project` übernehmen den konfigurierten Projektnamen. Features und Restrictions des Projekts setzt OpenTofu; was Incus verbietet, lehnt die native API beim Schreiben ab.

`Instance`, `File`, `Secret` und `SecretProvider` sind projektgebunden. Incus kann native Images, Profile, Netzwerke und Custom Volumes abhängig von `features.images`, `features.profiles`, `features.networks` und `features.storage.volumes` aus `default` erben. Ein Custom Volume gehört zu seinem Pool und dem effektiven Storage-Projekt. [Issue #75](https://github.com/sphr2k/incus-ops/issues/75)

`Instance.spec.networkRef` ist ein Objekt der Form `{name: services}` und benennt ein natives Incus-Netz; `kind: Network` ist optional. `IncusOps.spec.defaultNetwork` nennt das Netz aller Workload-Instanzen ohne eigenes `networkRef`; feste Adressen und `hostPorts` ohne `networkRef` beziehen sich darauf. Die Managementrollen nennen ihr Netz immer selbst, und das Feld gehört nicht zur Management-Identität. Der Reconciler prüft, dass das Netz existiert und im Zielprojekt sichtbar ist, bevor er die native `eth0`-NIC anlegt. Die optionalen Felder `ipv4Address` und `ipv6Address` geben Reservierungen für diesen Anschluss an. Incus verwaltet Subnetze und DHCP-Leases seiner Netze. Die Netzidentität und bestehende Anschlüsse bleiben bei einem erneuten Apply erhalten. Einen Netzwechsel wie Bridge zu OVN führt OpenTofu aus. Danach ändert eine Revision nur noch `networkRef` der betroffenen Instanzen. [Issue #82](https://github.com/sphr2k/incus-ops/issues/82) `Instance.spec.hostPorts` veröffentlicht Ports eines Containers auf allen IPv4-Adressen des Hosts, auf dem er läuft: `[{protocol: tcp, hostPort: 443, port: 8443}]` (Protokoll `tcp` oder `udp`). Der Verkehr kommt auf `127.0.0.1:<port>` im Container an. Das Feld setzt `networkRef` voraus, und das Projekt muss `restricted.devices.proxy: allow` tragen. Nativ sind das Proxy-Devices `hostport-<protokoll>-<hostPort>`. Jeder Eintrag kann zwei optionale Felder tragen. `nat: true` (Standard `false`) leitet den Port per nftables-DNAT an die Adresse `ipv4Address` des Containers weiter statt über einen `forkproxy`-Prozess von incusd auf `127.0.0.1`; das Feld setzt `ipv4Address` der Instanz voraus, sonst lehnt die Validierung die Revision ab. Weil kein Prozess den Port trägt, sollte er einen Neustart von incusd überleben; das ist noch nicht live belegt. Verbindungen vom Host selbst zur Listen-Adresse nutzen den NAT-Pfad nicht. `hostAddress` (IPv4-Adresse ohne Port, Standard `0.0.0.0`) setzt die Listen-Adresse des Devices, auch ohne `nat`. Im NAT-Modus ist eine konkrete Adresse des Hosts zu setzen: Incus legt das Device mit der Wildcard-Adresse zwar an, dass die DNAT-Regel damit Pakete trifft, ist nicht belegt. Ein geänderter Wert von `nat` oder `hostAddress` ist eine gewöhnliche Device-Änderung; für sie gelten die üblichen Neustartregeln von `allowRestart`.

Der Reconciler prüft deklarierte Pools vor ihren abhängigen Instanzen und Volumes. Ein fehlender Pool oder ein abweichender Treiber sperrt die abhängigen Schreibvorgänge mit `pool_unavailable`. Das Entfernen des Manifests ändert am Pool nichts.

### IncusOps und Management-Instanzen

`IncusOps.spec.reconcilerRef` und `brokerRef` wählen zwei verschiedene `Instance`-Ressourcen im selben Projekt. Beide deklarieren Image, Rootdisk, Instanzkonfiguration und Power-State über dieselbe API wie Workloads. Beide benötigen dieselbe gepinnte, öffentlich abrufbare OCI-Quelle in `spec.source.oci`. Die Pins lassen sich gemeinsam durch Renovate oder einen Renderer wie Helmfile pflegen. Für den Bootstrap ergeben sich die benötigten Pools aus den nativen Disks und referenzierten Volumes beider Instanzen.

`spec.brokerProviders` benennt die deklarierten Provider der Managementrollen. Der Broker erhält kein Zugangsdatum; Secret-Env und Secret-Dateien für Workloads löst der Reconciler auf und pusht sie an den Broker, der sie ausliefert, sobald die Managementrollen bereit sind. [Bootstrap-Vertrag](OPERATIONS.md#zielvertrag-für-lokalen-bootstrap-und-übergabe) · [Manifestbeispiel](../../projects/incus-ops/examples/monitoring/gitops/management.yaml)

#### Management-Zugangsdaten

Zertifikat und Schlüssel für Incus, ein optionales Git-Token und das Token jedes Doppler-Providers sind Bootstrap-Eingaben außerhalb des Sollzustands ([ADR-044](../adr/044-management-credentials-bootstrap-input.md)). Kein Manifest nennt sie. Sie liegen im festen Volume `ops-credentials`, das nur der Reconciler schreibgeschützt unter `/ops-credentials` einhängt:

```
ops-credentials
  incus-client.crt
  incus-client.key
  git-token              optional
  providers/<provider>   ein Token je Doppler-Provider, Dateiname = Provider-Name
```

Ein Doppler-`SecretProvider` deklariert nur Projekt und Config. Sein Token liest der Reconciler bei jedem Abruf aus `providers/<name>`; fehlt die Datei, meldet der Provider den Fehler im Status, und nur seine Ressourcen warten.

`IncusOps.spec.credentials` und `SecretProvider.spec.doppler.tokenRef` sind entfallen. Git-Admission, `incus-ops validate` und `render` lehnen beide mit einem Fehler ab, der ADR-044 nennt. Jeder `ops-`-Volume gehört incus-ops: Kein `localFile`-Provider, DNS-Verweis oder Registry-Verweis darf ihn nennen. Bestehende Deployments werden neu gebootstrappt; der Ablauf steht im [Management-Runbook](../runbooks/management-recovery.md#re-bootstrap-after-the-breaking-credential-release).

`IncusOps.spec.controlAPI` aktiviert die authentifizierte Operator-API des Reconcilers: Port, OIDC-Vertrauensregeln mit Issuer, Audience, Rolle und Pflicht-Claims sowie vertrauenswürdige Client-Zertifikats-Fingerprints. Alle Werte sind öffentlich. Der Reconciler übernimmt Änderungen aus der akzeptierten Revision ohne Management-Handoff; das Feld gehört nicht zur Management-Identität. [Vertrag](CONTROL-API.md)

### Cluster-Deklaration

`IncusOps.spec.cluster` meldet die Mitglieder eines Cluster-Deployments an. Kein Feld ist geheim, und kein Wert muss von Hand erzeugt werden.

- `standaloneMember` nennt das Mitglied, auf dem das Deployment läuft. Es behält die Managementrollen, seinen Broker am Control-Socket und alle Einträge des Standalone-Journals.
- `members[].name` und `members[].pools` binden ein Incus-Mitglied an seine freigegebenen lokalen Pools.
- `members[].enrollment` ist optional. Ohne Angabe übernimmt incus-ops die Markierung `user.incus-ops.enrollment` des Mitglieds oder erzeugt eine UUID und schreibt sie dort hin; die Markierung hält die Anmeldung über Neustarts stabil. Eine angegebene UUID muss einer vorhandenen Markierung gleichen; eine abweichende Markierung überschreibt incus-ops nie, der Handoff bricht vorher ab.
- Jedes andere Mitglied deklariert `broker.address`: `ip:port` des privaten mTLS-Endpunkts seines Brokers, eine IP-Adresse im OVN-Netz der Broker-Rolle (liegt im `ipv4.address`-Subnetz, falls deklariert). Die Epoch leitet incus-ops aus der Anmeldung ab, die Pins lernt der Reconciler selbst ([#500](https://github.com/sphr2k/incus-ops/issues/500)). Das Standalone-Mitglied deklariert keinen Broker.

Ein Manifestsatz mit Deklaration ist ein Cluster-Manifest: Jede Instance und jedes StorageVolume braucht `spec.placement.member` auf einem angemeldeten Mitglied, die Managementrollen auf `standaloneMember`. Der Pool eines lokalen Volumes muss auf dessen Mitglied freigegeben sein, und ein IncusOps `v1alpha3` setzt `prune: false`. Eine Laufzeit im Cluster-Modus lehnt eine Deklaration anderer Mitglieder oder Anmeldungen ab.

Die Deklaration gehört zur Management-Identität. Fügt eine Revision sie einem Deployment hinzu, das mit `--cluster-member` gebootstrapt wurde, schaltet der Management-Handoff den Reconciler ohne manuellen Schritt in den Cluster-Modus: Er markiert die Mitglieder, legt `cluster-config.json` im Handoff-Verzeichnis ab und ersetzt `-cluster-member` durch `-cluster-config`; der Reconciler migriert sein Journal beim ersten Start. In der Umschalt-Revision bleiben alle bestehenden Instances und Volumes auf `standaloneMember`; eine Revision, die eines davon verschiebt, lehnt der Reconciler vor dem Handoff ab. Die laufende Version muss das Feld bereits kennen, ein Image-Wechsel gehört deshalb in eine eigene Revision. Spätere Handoffs übernehmen geänderte Pools und Broker-Adressen; Entfernen, Hinzufügen oder Neuanmelden von Mitgliedern lehnen sie ab. Ein frischer Bootstrap mit `--cluster-member <standaloneMember>` startet den Reconciler direkt im Cluster-Modus. [Vertrag](CLUSTER-DEPLOYMENT.md#5-transition-upgrades-and-observability)

Beispiel: Das Deployment läuft auf `xps` und meldet `oci` an. Die Broker-Rolle hängt am OVN-Netz `mesh` (`ipv4.address: 10.20.0.1/24`).

```yaml
apiVersion: incus-ops.io/v1alpha3
kind: IncusOps
metadata: {name: incus-ops, project: ops}
spec:
  # reconcilerRef, brokerRef, brokerProviders wie bisher
  prune: false
  cluster:
    standaloneMember: xps
    members:
      - name: xps
        pools: [local]
      - name: oci
        pools: [local]
        broker:
          address: 10.20.0.12:7443
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: ops-reconciler, project: ops}
spec:
  placement: {member: xps}
  networkRef: {kind: Network, name: mesh}
  # übrige Felder unverändert; ebenso die Broker-Rolle auf xps
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata: {name: edge, project: ops}
spec:
  placement: {member: oci}
  storagePool: local
```

### Zielvertrag für Mounts und Dateien

`Instance.spec.storagePool` setzt den Standardpool für die Rootdisk und für Einträge in `spec.mounts`. Jeder Mount benennt ein Volume und einen absoluten Pfad. Optional sind `pool` und `readOnly`. Die Normalisierung erzeugt daraus dieselben nativen Disk-Geräte wie die explizite Schreibweise. Sie weist Kollisionen bei Gerätenamen und Zielpfaden ab. Eine Änderung am Pool einer vorhandenen Rootdisk erfordert eine separate Migration.

`File.spec.content` enthält genau einen begrenzten UTF-8-Inhalt. Unter `Instance.spec.files` wählt jeder absolute Pfad entweder ein gleichprojektiges `{fileRef: name}` oder einen einzelnen `{secretRef: {name, key}}`. Der Reconciler bereitet `File`-Revisionen in eigenem Storage vor und mountet die einzelne Datei schreibgeschützt. Ein laufender Prozess behält seinen Mount bis zu einem erlaubten Wechsel. Alte Revisionen dürfen erst entfernt werden, wenn keine Instanz oder laufende Operation sie mehr verwendet. [VictoriaMetrics-Beispiel](../../projects/incus-ops/examples/monitoring/gitops/README.md)

## Lifecycle-Version

`incus-ops.io/v1alpha3` ist für Instance und IncusOps verfügbar. Instances ermitteln ihre Quellart vor der Normalisierung. Eine Instance kann auch `spec.imageRef: {name: image}` auf ein gleichprojektiges Image v1alpha1 setzen. Das Image enthält `spec.architecture` und dieselbe `spec.source` wie eine Inline-Quelle. `imageRef` schließt eine weitere Quelle aus.

IncusOps v1alpha3 aktiviert Prune standardmäßig. `spec.prune: false` pausiert Prune. Nur eine Instance oder ein StorageVolume mit effektivem Delete kann nach Entfernen ihres Manifests in den Prune-Pfad gelangen. Maßgeblich ist der zuletzt angewendete, am Objekt gespeicherte Schlüssel `user.incus-ops.deletion-policy`, nicht der aktuelle Git-Stand. Die [Defaults-Referenz](DEFAULTS.md) und die [Migrationsvorschau](LIFECYCLE-MIGRATION.md) dokumentieren Werte und Versionswechsel.

## 3. Instance API

```yaml
---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "Instance",
  metadata: {
    name: "demo",
    project: "home",
  },
  spec: {
    powerState: "Running",
    rootLifecycle: "Disposable",
    updatePolicy: "RecreateRoot",
    deletionPolicy: "Retain",
    configurationRefs: [{name: "demo-config"}],
    incus: {
      type: "container",
      source: {
        type: "image",
        server: "https://docker.io",
        protocol: "oci",
        alias: "library/alpine:3.22",
      },
      profiles: [
        "default",
      ],
      config: {
        limits.cpu: "1",
        limits.memory: "256MiB",
        oci.entrypoint: "/bin/sleep infinity",
      },
      devices: {
        data: {
          type: "disk",
          pool: "local",
          source: "demo-data",
          path: "/data",
        },
      },
    },
    dependsOn: [{
      kind: "StorageVolume",
      name: "demo-data",
      pool: "local",
    }],
  },
}
```

Beispiel-Registry-URL und OCI-Source-Übersetzung vor Deployment mit echtem API-Client prüfen; für reproduzierbare Produktion Digest-Referenz statt Tag. `type` ist Incus `container` oder `virtual-machine`, nicht `oci`; OCI ergibt sich aus der Image-Quelle und dem beobachteten Image-Typ. Nicht `protocol: oci` für Systemcontainer verwenden. Für HAOS ist `source` entweder beim manuellen Import angelegt oder per vorab importiertem nativen Image adressiert; keine hypothetische HAOS-Registry erfinden.

**Heutige Manifestversionen.** `powerState` akzeptiert `Running`, `Stopped` oder `Unmanaged` (Standard in v1alpha1: Unmanaged, in v1alpha2: Running). `Running` ist gewünschter Incus-Status, nicht App-Gesundheit; darf bei Init-Fehler erst nach Backoff erneut versucht werden. `powerState` ist die einzige Angabe der Laufabsicht, auch für den Host-Start ([ADR-037](../adr/037-power-policy-host-start.md)).

#### Startoptionen im Zielmodell

Die folgende Tabelle beschreibt den [Zielvertrag](../adr/043-resource-lifecycle.md#betriebszustand). Die Felder `autoStart` und `autoRestart` gelten nur für `incus-ops.io/v1alpha3`. `restartOnCrash` ist entfallen und wird abgelehnt.

`spec.powerState` beschreibt den gewünschten Betriebszustand. `spec.autoStart` bezeichnet den automatischen Start beim Start des Hosts oder Incus-Daemons. `spec.autoRestart` bezeichnet den Wiederanlauf nach einem unerwarteten Prozessende. Beide Optionen sind boolesch. Bei einer Secret-Bindung führt incus-ops die angeforderten Starts nach bestätigter Bereitstellung aus. Beide nativen Incus-Schalter bleiben dabei deaktiviert.

| `spec.powerState` | `spec.autoStart` | `spec.autoRestart` | Wenn die Instanz steht |
| --- | --- | --- | --- |
| `Running` | fest `true` | fest `true` | Start nach Erfüllung der Voraussetzungen, unabhängig vom Anlass |
| `Stopped` | fest `false` | fest `false` | Gestoppt lassen |
| `Unmanaged` | frei, Standard `false` | frei, Standard `false` | Nur bei einem passenden aktivierten Startanlass starten |

Feste Werte können entfallen oder übereinstimmend angegeben werden. Ein Widerspruch ist ein Fehler dieser Deklaration. Bei Unmanaged sind beide Optionen unabhängig. Bei einer Secret-Bindung lehnt die Deklaration `autoStart: true` und `autoRestart: true` ab, weil der Reconciler für solche Instanzen noch keinen Start- oder Absturzanlass belegen kann. Ein manueller Stopp ist kein Absturz. Der Neustart des Reconcilers allein ist kein Hoststart.

#### Native Startoptionen im Manifest

In `spec.incus.config` sind `boot.autostart`, `boot.autostart.*` und `boot.autorestart` unabhängig vom Wert verboten. Auch bei Instanzen mit Secret-Bindung müssen die Schlüssel fehlen. Ein explizites `"false"` ist ungültig.

**Heutige Umsetzung.** Bei `Running` setzt incus-ops für Management-Rollen und andere Workloads die nativen Optionen `boot.autostart` und `boot.autorestart` auf `"true"`. Bei `Stopped` stehen beide auf `"false"`. Für Workloads mit Secret-Bindung stehen beide Optionen unabhängig vom `powerState` auf `"false"`. Bei `Unmanaged` ohne Startvorgaben entfallen die abgeleiteten Boot-Werte. Der Reconciler startet Secret-gebundene Instanzen nur nach aktueller Broker-Freigabe. Bleibt ein Start unbestätigt, wird er nach einer wachsenden Wartezeit erneut autorisiert. Das Starten von `Unmanaged`-Instanzen mit Startvorgaben über den Reconciler ist noch nicht umgesetzt.

Nur `kind: Instance` unterstützt `incus-ops.io/v1alpha2`. Bestehende
`v1alpha1`-Dokumente und gespeicherte Snapshots behalten ihre bisherige
Power Policy; das Upgrade der Binärdatei startet sie nicht ungeplant.
Eine Umstellung auf v1alpha2 ist eine explizite Manifeständerung. Für ein
bisher unverwaltetes Objekt muss dabei `powerState: "Unmanaged"` gesetzt werden,
wenn es unverwaltet bleiben soll.

`Running` ist ein dauerhafter Laufwunsch. Nach einem Prozessende oder einem manuellen Stopp startet der Reconciler die Instanz beim nächsten zulässigen Abgleich. Er speichert keine Startversuche. Für Wartung gilt `Stopped` oder eine Reconcile-Pause.

**Inkompatible Änderung.** Das Feld `restartOnCrash` entfällt. Manifeste, die es angeben, werden abgelehnt. Ein Workload, der bisher mit `restartOnCrash: false` lief, muss `powerState: Unmanaged` angeben, wenn er ohne Startvorgaben bleiben soll. Ein explizites `Stopped` bleibt wirksam.

`health.mode` ist in v1alpha2 standardmäßig `Instance`. Die Probe prüft
den nativen Incus-Status unter einem aktuell verifizierten Sollstand.
`TCP` prüft zusätzlich einen Listener auf `health.port` an der dem
Workload zugeordneten privaten statischen IPv4-Adresse eines verwalteten
Netzes. `Disabled` schaltet die Probe aus. Der Reconciler gibt
Statuswechsel als `health`-Ereignisse mit `Up`, `Down` oder `Unknown`
aus. Health beeinflusst weder die Power Policy noch die Secret-Freigabe.


`rootLifecycle`: `Persistent` (default) oder `Disposable`; `updatePolicy`: `Manual` (default), `RecreateRoot` nur für ausdrücklich disposable OCI, nicht VM/Systemcontainer. Native `incus.source` ist Create-/Image-Intent, keine wiederholt auszuführende Aktion. Für Adoption existierender Instanzen darf source fehlen; keine Erstellung ohne Quelle bzw. explizite Empty-Policy. Zulässige Source-Varianten im MVP: image/local fingerprint und OCI registry; `migration`, `copy`, Snapshot-Restore/Backup-Import etc. nur außerhalb kontinuierlicher Reconciliation. VM-/Systemcontainer-OS-Updates innerhalb des Guests, Image-Manifest nicht als Update-Anweisung. Native `ephemeral: true`, `restore`, `disk_only`, `start` als User-Spec, `volatile.*`, `image.*` und `stateful`-Operationen ablehnen. `architecture`, `type`, Root-Pool/Source und nicht live-updatable Konfigurationsfelder getrennt klassifizieren; bei Unsicherheit blockieren statt neu erstellen. `incus.config`/`devices` standardmäßig explizite verwaltete Felder, nicht volle PUT-Replacement-Semantik; siehe Reconciliation.

### Neue VM aus einem Bootstrap-Image

Zur Erstanlage deklariert die VM eine [Inline-Quelle](#inline-image-quellen) mit einer XZ-komprimierten QCOW2. Sie gibt eine HTTPS-URL aus einem freigegebenen Ursprung, den SHA-256 der komprimierten Datei und die native Architektur an.

```kyaml
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "Instance",
  metadata: {
    name: "example-vm",
    project: "home",
  },
  spec: {
    powerState: "Running",
    rootLifecycle: "Persistent",
    updatePolicy: "Manual",
    deletionPolicy: "Retain",
    source: {
      disk: {
        url: "https://images.example.org/vms/example-x86_64.qcow2.xz",
        format: "qcow2",
        compression: "xz",
        sha256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
      },
    },
    incus: {
      type: "virtual-machine",
      architecture: "x86_64",
      profiles: [
        "vm-lan",
      ],
      config: {
        limits.cpu: "2",
        limits.memory: "4GiB",
      },
    },
  },
}
```

Aus dem geprüften Download entsteht per Import ein nativer Incus-Fingerprint für die Erstanlage. Ein geänderter Download-Digest meldet `ImageUpdatePending` und erhält die Rootdisk. Fehlt eine zuvor verwaltete persistente VM, meldet der Reconciler `RecoveryRequired`.

### HAOS (Adoption statt Neuimport als Reconcile-Operation)

```yaml
---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "Instance",
  metadata: {
    name: "homeassistant",
    project: "home",
  },
  spec: {
    powerState: "Running",
    rootLifecycle: "Persistent",
    updatePolicy: "Manual",
    deletionPolicy: "Retain",
    incus: {
      type: "virtual-machine",
      config: {
        limits.cpu: "2",
        limits.memory: "4GiB",
        security.protection.delete: "true",
      },
    },
  },
}
```

Erfordert manuelles Erstellen/Import der HAOS-VM und explizite Adoption. `devices` bleiben unowned, solange nicht angegeben; USB und Bridge bewusst erst nach Funktionsprüfung deklarieren. HAOS Secure-Boot-Einstellung der Gast-VM nicht mit Secure Boot des IncusOS-Hosts verwechseln. VM nicht über init-Wrapper verwalten.

### Inline-Image-Quellen

`Instance.spec.source` enthält genau eine Variante und setzt `spec.incus.architecture` voraus. Für die Erstanlage kann alternativ die native `spec.incus.source` gesetzt werden. Bei Adoption darf die Quelle fehlen. Der Reconciler bereitet die Inline-Quelle bei Bedarf vor und verwendet den bestätigten nativen Incus-Fingerprint.
| Variante | Vertrag |
|---|---|
| `oci` | `registry` ist ein HTTPS-Ursprung ohne Benutzerinfo, Pfad, Query oder Fragment. `repository` ist der OCI-Repository-Pfad ohne Tag oder Digest. `digest` ist `sha256:` gefolgt von 64 kleingeschriebenen Hexzeichen. Der optionale `pullSecretRef.name` verweist im selben Projekt auf ein [RegistryAuth-Secret](#registryauth-secret-entwurf). OCI-Images sind Quellen für `incus.type: container`. |
| `disk` | `url` ist eine absolute, vom Betreiber zugelassene HTTPS-Download-URL ohne Zugangsdaten. Die erste Version unterstützt `format: qcow2` mit `compression: none` oder `xz`. `sha256` enthält 64 kleingeschriebene Hexzeichen und prüft die heruntergeladenen Bytes vor dem Entpacken. Eine Disk ist die Erstanlage-Quelle für `incus.type: virtual-machine` mit explizit passender Architektur, `rootLifecycle: Persistent`, `updatePolicy: Manual` und `deletionPolicy: Retain` oder den entsprechenden Defaults. |

```kyaml
{
  "apiVersion": "incus-ops.io/v1alpha1",
  "kind": "Instance",
  "metadata": { "name": "app", "project": "demo" },
  "spec": {
    "powerState": "Running",
    "source": {
      "oci": {
        "registry": "https://ghcr.io",
        "repository": "example-org/app",
        "digest": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
        "pullSecretRef": { "name": "ghcr-read" }
      }
    },
    "incus": { "type": "container", "architecture": "x86_64" }
  }
}
```

Der Snapshot validiert die Referenz auf das `RegistryAuth`-Secret im Projekt der Instanz. Private OCI-Imports erfordern einen projektlokalen nativen Image-Speicher mit `features.images=true`. Gleichwertige Quellen können denselben bestätigten nativen Import verwenden. Ein neuer QCOW2-Digest an einer bestehenden persistenten VM meldet `ImageUpdatePending` und erhält ihre Rootdisk. [Import und Wiederanlauf](RECONCILIATION.md#deklarativer-image-import) · [Issue #77](https://github.com/sphr2k/incus-ops/issues/77)

## 4. Volume API

```yaml
---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "StorageVolume",
  metadata: {
    name: "demo-data",
    project: "home",
  },
  spec: {
    pool: "local",
    deletionPolicy: "Retain",
    incus: {
      content_type: "filesystem",
      config: {
        size: "10GiB",
      },
    },
  },
}
```

Native `type=custom` intern erzwingen; keine image-/instance-Volumes manipulieren. `content_type`, pool, project, name immutable. Resize nur wenn Capability/Storage-Treiber sicher unterstützt, kein Shrink im MVP. Löschung nur durch Pruning: der zuletzt angewendete Schlüssel `user.incus-ops.deletion-policy` muss `Delete` sein, das Volume darf keine nativen Nutzer (`used_by`) und keinen Löschschutz haben, und Marker sowie Erstellungszeit müssen unverändert sein. Snapshots blockieren die Löschung. Kein implizites Copy/Import. Referenzen aus `devices` automatisch auf managed Volume im selben effektiven Projekt auflösen; externes existierendes Volume als Referenz zulässig und nicht adoptieren. Volume `used_by` vor jeder riskanten Operation prüfen. Keine automatische Initialkopie (`initial.copy`) für Secret-Socket- oder Wrapper-Volumes.

## 5. Secret API

```yaml
---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "SecretProvider",
  metadata: {
    name: "doppler",
    project: "home",
  },
  spec: {
    type: "doppler",
    doppler: {
      project: "home",
      config: "prod",
    },
  },
}
---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "Configuration",
  metadata: {
    name: "demo-config",
    project: "home",
  },
  spec: {
    env: {
      API_KEY: {valueFrom: {secretRef: {provider: "doppler", key: "DEMO_API_KEY"}}},
      DATABASE_URL: {valueFrom: {secretRef: {provider: "doppler", key: "DEMO_DATABASE_URL"}}},
    },
  },
}
```

Der Reconciler kompiliert pro OCI-Instanz einen internen Grant für genau die gewählten Ausgaben. Sensible Environment-Namen wie `LD_PRELOAD`, `LD_LIBRARY_PATH` und `PATH` bleiben gesperrt. Fehlende Ausgaben blockieren den Start. Das Entfernen der Referenzen sperrt den bisherigen Listener. Bereits laufende Prozesse behalten erhaltene Werte bis zum Stop.

### Secret-API im Zielvertrag

Ein projektgebundenes `Secret` stellt benannte Ausgaben bereit. `spec.provider` wählt einen im selben Snapshot deklarierten `SecretProvider`. Fehlt `spec.type`, gilt `Workload`. Ein Secret kann von mehreren berechtigten Instanzen im selben Projekt referenziert werden.

```kyaml
{
  "apiVersion": "incus-ops.io/v1alpha1",
  "kind": "Secret",
  "metadata": { "name": "demo-secrets", "project": "demo" },
  "spec": {
    "provider": "doppler",
    "extract": { "database": { "key": "DEMO_DATABASE" } },
    "keys": {
      "api-key": "DEMO_API_KEY",
      "database-auth": { "template": "{{ .database.username }}:{{ .database.token }}" }
    }
  }
}
```

Jeder Eintrag in `spec.keys` ist ein Provider-Key als String oder ein Objekt mit genau einem der Felder `key` und `template`. Ein String ist die Kurzform für `{key: "<provider key>"}`. `extract` ordnet lokale Aliase expliziten Provider-Keys zu. Der Broker dekodiert referenzierte Extraktionen als JSON-Objekte und rendert `text/template` mit diesen Objekten als Eingabe. Eingabe- und Ausgabegrößen sind begrenzt. Ungültiges JSON, fehlende Felder und Renderfehler blockieren die betroffene Auflösung. Templates arbeiten ausschließlich auf den freigegebenen Objekten.

Die `Instance` wählt aus einem `Workload`-Secret einzelne Ausgaben über `spec.secretEnv` für Umgebungseinträge oder über `spec.files` mit `secretRef: {name, key}` für Dateiziele. `key` benennt dabei die logische Ausgabe des Secrets. Der Broker führt intern einen Grant pro Instanz und gibt nur die ausgewählten Ausgaben frei. Für Env gelten weiterhin eindeutige POSIX-Namen und die bestehenden Prüfungen für Kollisionen und gefährliche Namen. Init ruft die aktuellen Werte bei jedem autorisierten Start ab.

`SecretProvider.spec.maxAge` akzeptiert für `type: doppler` eine positive Go-Dauer wie `"1m"`. Der erste autorisierte Abruf lädt die deklarierte Doppler-Config in den RAM des Brokers. Ein Snapshot ist bis `maxAge` nach dem erfolgreichen Abruf nutzbar. Der erste Abruf danach lädt neu. Ohne `maxAge` fragt der Broker die ausgewählten Provider-Keys bei jedem Abruf online ab. Die Grant-Ausgaben der Instanz bestimmen in beiden Fällen, welche Werte ausgeliefert werden.

Der periodische Abruf verwendet `Instance.spec.secretRefresh`. Ein positives Zeitintervall wie `interval: "5m"` aktiviert den Abruf. Ein fälliger Check verlangt einen erfolgreichen Online-Abruf für die laufende Prüfrunde, auch bei einem noch gültigen Provider-Snapshot. `restartOnChange` ist optional und standardmäßig `false`. Der Wert `true` erfordert ein Intervall und unterliegt den [Lifecycle-Regeln für Rotation](SECRETS.md#refresh-und-rotation).

Für den Übergang werden vorhandene `SecretBinding`-Manifeste und Fixtures auf ein eigenständiges `Secret` und Referenzen in der `Instance` migriert. Im [Zielvertrag in #75](https://github.com/sphr2k/incus-ops/issues/75) entfällt das Manifest-Kind `SecretBinding`. Der pro Instanz kompilierte Broker-Grant bleibt ein interner Laufzeitdatensatz.

### RegistryAuth-Secret (Entwurf)

`Secret.spec.type: RegistryAuth` definiert einen projektgebundenen Pull-Zugang. Mehrere OCI-Images können dieses Secret nutzen. `scope.registry` verwendet dieselbe HTTPS-Ursprungsform wie `source.oci.registry`. Der Vergleich verwendet den kanonischen HTTPS-Ursprung, inklusive normalisiertem Hostnamen und effektiver Portnummer. `scope.repositories` enthält eine nicht leere Liste exakter OCI-Repository-Pfade. Die private Betreiberkonfiguration begrenzt zusätzlich die zulässigen Provider-Keys und Ziele je Projekt. Beide Berechtigungsprüfungen müssen vor der Auflösung erfolgreich sein.

```kyaml
{
  "apiVersion": "incus-ops.io/v1alpha1",
  "kind": "Secret",
  "metadata": { "name": "ghcr-read", "project": "demo" },
  "spec": {
    "type": "RegistryAuth",
    "provider": "doppler",
    "scope": { "registry": "https://ghcr.io", "repositories": ["example-org/app"] },
    "extract": { "login": { "key": "GHCR_PULL" } },
    "keys": {
      "username": { "template": "{{ .login.username }}" },
      "password": { "template": "{{ .login.token }}" }
    }
  }
}
```

`RegistryAuth` verwendet dieselben `spec.keys` und `spec.extract` wie `Workload`. Es verlangt genau `username` und `password` als nicht leere Ausgaben. Ausschließlich ein autorisierter Image-Import darf diese Ausgaben anfordern. Instanzreferenzen für Env und Dateien weisen diesen Typ ab. Das Token aus Doppler kann als Passwort eingesetzt werden. Der Importer serialisiert die geprüfte Ausgabe bei Bedarf als temporäre `auth.json`. [Auflösung, Übergabe und Rotation](SECRETS.md#registry-auth-für-image-import-entwurf)

Als Kompatibilitätserweiterung kann `spec.dockerConfigKey` in einer späteren Stufe alternativ zur Projektion über `keys` und `extract` auf einen vollständigen JSON-Wert aus Doppler verweisen. Die Erweiterung liest für den bereits autorisierten Registry-Ursprung genau den passenden `auths`-Eintrag und projiziert ihn auf dieselben zwei Felder. Der erste Decoder für `RegistryAuth` akzeptiert das Feld erst mit implementierter Kompatibilitätsprüfung. [Registry-Auth-Dateiformat](https://github.com/containers/image/blob/main/docs/containers-auth.json.5.md)

## 6. Parsing, Normalisierung und Schema

Ein Git-Quellverzeichnis kann gemeinsame Werte in `platform.yaml` und explizite `.gotmpl`-Vorlagen enthalten. Das Ergebnis durchläuft denselben Decoder wie direkt geschriebene Ressourcenmanifeste. [Konfigurationsvertrag und Beispiele](PLATFORM-CONFIGURATION.md)

Ressourcenmanifeste können eingerücktes YAML, [KYAML](https://kubernetes.io/docs/reference/encodings/kyaml/) oder kompatible JSON-Objekte verwenden. Mehrere Dokumente lassen sich mit `---` trennen. Lokale Validierung und Git-Snapshots lesen dieselbe Eingabe mit dem gemeinsamen Decoder. Dieser prüft doppelte und nichtstring Schlüssel sowie Merge-Keys, Anchors, Aliases und explizite Tags vor dem Rendern. Er rendert anschließend intern KYAML und validiert die gerenderte Fassung mit denselben strikten Feld- und Typprüfungen. Boolesche Werte werden als `true` oder `false` geschrieben. Native String-Maps erwarten weiterhin Strings. Daher beispielsweise `limits.cpu: "1"` und `boot.autostart: "false"` schreiben. Dokument-/Datei-/Repo-Größenlimits, Pfadvalidierung, keine Symlinks außerhalb des Arbeitsbaums, keine Submodules/Exec-/Kustomize-Plugins. `apiVersion` Dispatch explizit; unbekannte Version/Kind lässt die gesamte neue Revision nicht aktiv werden. Keine stillen Defaults, die Ressourcen verändern: Defaulting dokumentieren und deterministisch vor Hashing anwenden. Kanonischer Hash über validiertes normalisiertes JSON, sortierte Map-Keys, Listenreihenfolge erhalten wo semantisch (Profiles/argv). Git-SHA und specHash getrennt; Kommentare/Whitespace ändern nicht die Spec. Schema als versioniertes JSON Schema aus kontrollierten Typen plus manuelle Cross-Field-Regeln; Unit-/Golden-Tests pro Kind, negative Tests, Roundtrips. Keine Annahme dass Go Embedding bei yaml/json automatisch gleich serialisiert.

## 7. Export, Format und Tooling

```sh
incus-ops reconcile validate -project example manifest.yaml binding.json
```

Der Befehl prüft die angegebenen Dateien als gemeinsamen Satz ohne Serververbindung. `-project` liefert den Standard für ein fehlendes `metadata.project`. Er prüft deklarierte Identitäten, Referenzform und Zyklen im Satz. Effektive Projektzuordnung und Existenz externer Abhängigkeiten erfordern einen Server. Für ein Binding an eine bestehende Instanz ohne `source` muss der spätere Preflight den tatsächlichen OCI-Typ bestätigen.

Der erste Decoder akzeptiert Retain, Custom-Volumes vom Typ `filesystem` und Image-Quellen per lokalem Fingerprint oder HTTPS-OCI-Registry. Die statische Allowlist für native Config umfasst `limits.cpu`, `limits.memory`, `security.protection.delete`, `oci.entrypoint`, `oci.cwd` sowie die numerischen, nicht root zugeordneten `oci.uid` und `oci.gid` bei OCI-Containern und `size` bei Volumes. Explizite Geräte sind auf Disks aus Storage-Pools begrenzt. Umgebungswerte in `incus.config` sind in diesem Stand nicht freigegeben. Für Secrets gibt es Referenzen über `SecretBinding`. Explizites `null` ablehnen, stattdessen Felder auslassen. Der lokale Befehl liest bis zu 128 Dateien mit zusammen höchstens 1 MiB und 1024 Dokumenten.

### Non-root OCI-Workloads

Unprivilegierte Incus-Container und der Prozess-UID/GID innerhalb des Containers sind getrennt. Image-Defaults aus dem OCI-`User` bleiben erhalten, solange Git keine Override setzt. Explizite `oci.uid`/`oci.gid` dürfen nur nicht-root numerische Identitäten setzen; `0` und der Incus-Sentinel `4294967295` sind abgelehnt. Der Reconciler darf nur ein Image-Default durch ein deklariertes Identity-Feld ersetzen, niemals eine fremde Override. Laufende Identity-Wechsel sind nicht live-updatable und erfordern gestoppte Workloads mit erlaubtem Restart.

Persistente Volumes deklarieren `initial.uid`/`initial.gid` bei der Erstellung; spätere Änderungen an diesen Keys sind unsupported, damit vorhandene Daten nicht still umgestellt werden. Secret-Sockets bleiben exklusiv gemountet; bei abweichender Image-GID erlaubt `oci.gid` den Beitritt zur Broker-Gruppe ohne Socket-Mode-Erweiterung. Images, die root benötigen, behalten ihr Image-Default, bis ein geprüfter Override oder ein separates Migrationsthema entschieden ist. Bestehende Root-Workloads und ihre Daten werden nicht still auf eine andere Identity umgestellt.

`incus-ops reconcile render` zeigt lokal gerenderte und validierte Ressourcenmanifeste; `plan` zeigt create/update/no-op/block/prune mit redacted Diff, niemals secret-bearing Felder oder komplette native GETs ausgeben. Später `import` native Instance/Volume in Manifest (nur lesend; Credentials/volatile/image/restore entfernen; explizite Adoption separat). Optionaler Compose-Importer als Übersetzer, keine Runtime-Abhängigkeit und kein eigener Stack-Kind im MVP. Verzeichnisse als Gruppierung, Source-Pfad explizit. Kustomize später nur ohne ausführbare Plugins.

## Öffentliche DNS-Hostnamen einer Instance

`Instance.spec.dns` enthält die gewünschten Hostnamen. Jeder Eintrag referenziert einen `DNSProvider` im selben Projekt mit `providerRef.name`. Eine Instance kann mehrere Hostnamen und Provider verwenden. Reconciler und Broker dürfen keine Veröffentlichung deklarieren. Gemäß [ADR-045](../adr/045-integrated-ingress-auth-and-projections.md) ([#686](https://github.com/sphr2k/incus-ops/issues/686)) können `http`- und `tlsPassthrough`-`Ingress`-Ressourcen ihren Hostnamen künftig auch direkt mit `dnsProviderRef` am `Ingress` veröffentlichen, ohne ihn auf der Gateway-`Instance` zu wiederholen.

```text
spec:
  dns:
    - hostname: "web.apps.example.net"
      providerRef:
        name: "edge"
    - hostname: "charts.apps.example.net"
      providerRef:
        name: "edge"
```

Der Provider deklariert mit `spec.allowedDomains` eine nichtleere Liste erlaubter Domains. Jede Domain erlaubt ihren eigenen Namen und Subdomains an einer Labelgrenze. Alle erlaubten Domains liegen innerhalb der autoritativen Zone. Für `spec.type: cloudflare` enthält `spec.cloudflare` die Felder `zoneID`, `zone`, `target`, `owner` und `tokenRef`.

Der Target-Typ bestimmt A, AAAA oder CNAME. Pro Zone und Hostname können A und AAAA gleichzeitig existieren. Doppelte Ansprüche auf einen Record-Typ sowie ein CNAME neben einem Adress-Record werden bei der Validierung abgelehnt. Cloudflare liefert die Records als DNS-only. Routing und TLS liegen beim Ingress.

`tokenRef: {name: cf-dns, key: token}` wählt den einzelnen Output eines `DNSAuth`-Secrets. Sein SecretProvider muss im Broker freigegeben sein. Der Token braucht Zone Read und DNS Write für diese Zone. Der Reconciler erhält ihn über die bestätigte Broker-Policy und einen Unix-Socket auf dem bestehenden ACK-Volume. Ein `DNSAuth`-Secret kann denselben Token mit `spec.instanceRefs` gezielt für die Umgebung ausgewählter Instanzen desselben Projekts freigeben. Die Instanz wählt den Output über `spec.secretEnv`. So kann etwa Caddy ACME-DNS-Challenges ausführen. Eine Allowlist des `DNSProvider` begrenzt dessen Records. Die direkt autorisierte Instanz erhält die Berechtigungen des Cloudflare-Tokens.

Der DNS-Controller läuft nach dem Handoff im bestehenden Reconciler. Er plant anhand der frischen Git-Revision und prüft Zone und Ownership vor Schreibzugriffen. Ein Cloudflare-Kommentar `incus-ops:<hash>` bindet den Record an Owner und Projekt. Fremde oder mehrdeutige Einträge blockieren den betroffenen Provider. Verschwindet ein Hostname aus den Manifesten, löscht der Provider den Record, sofern er den Kommentar eines Projekts des Deployments trägt und ein A-, AAAA- oder CNAME-Record innerhalb der erlaubten Domains ist. Records anderer Owner, anderer Projekte und Records ohne diesen Kommentar bleiben unberührt. Ein fehlender Token oder ein Cloudflare-Fehler blockiert den DNS-Abgleich für den betroffenen Provider.

Für manuelle Inspektion und Änderungen unterstützt `cf dns records` die DNS-Operationen. Die CLI stellt keinen einbettbaren Go-Provider bereit. Der Reconciler muss den Token aus dem Broker pro Client übergeben und den Cloudflare-Aufruf innerhalb derselben revisionsgebundenen Schreibfreigabe abbrechen können. Dafür verwendet er den gepinnten ExternalDNS-Cloudflare-Provider mit dem offiziellen Cloudflare Go SDK. Im Verzeichnis `projects/incus-ops` reproduziert `go run ./internal/instancedns/cloudflaregen ./third_party/external-dns-cloudflare` den DST-Patch.

## ScrapeTarget

A project-scoped `ScrapeTarget` adds a target to Prometheus-compatible file
discovery. Select an instance and its effective named network with
`spec.instanceRef.name` and `spec.instanceRef.network`, and declare
`spec.port`. The observer must find one usable global-scope address on one
matching running attachment. Missing, unresolved, down or ambiguous
attachments are omitted until the observer can resolve them. Instance
references always resolve in the manifest project.

Alternatively, set `spec.endpoint` to an absolute HTTP or HTTPS endpoint.
The endpoint owns the host, scheme, port and path. URL userinfo, query
strings, fragments and escaped paths are rejected. Keep authentication in
the scraper configuration and leave credentials out of endpoint paths and
labels. The manifest owns `job` and `instance` identity through its name and
project. Application labels cannot override these or internal scrape labels.

`IncusOps.spec.scrapeDiscoveryConsumerRefs` explicitly names each authorized
same-project scraper container. The reconciler creates and verifies a dedicated
owned volume per consumer and mounts it read-only on that consumer. It writes
the same discovery JSON to every authorized volume. See the [examples](../../projects/incus-ops/examples/monitoring/scrape-discovery/).

### Pre-start initialization (`Instance.spec.preStart`)

Broker-bound OCI containers may declare up to 8 shell-free `preStart` steps executed sequentially by `incus-ops-init` after materializing configuration files and environment variables, before replacing the process with the workload entrypoint:

```text
spec:
  preStart:
    - name: "certgen"
      argv:
        - "envoy-gateway"
        - "certgen"
        - "--local"
        - "--config-home"
        - "/var/lib/envoy-gateway"
      unlessExists: "/var/lib/envoy-gateway/certs/envoy-gateway/tls.crt"
      timeout: "30s"
      passWorkloadEnv: false
```

- `name` (required, unique per Instance) identifies the step in launch contracts and failure errors.
- `argv` (required, 1–64 entries) executes directly without a shell, supporting distroless OCI images.
- `workingDir`, `unlessExists` (skip if path exists via `Lstat`), and `onlyIfExists` (run only if path exists via `Lstat`) require canonical absolute paths; `unlessExists` and `onlyIfExists` cannot be identical.
- `timeout` accepts whole-second Go durations from `1s` to `90s` (default `30s`, total across all steps at most `90s` to stay within the broker's startup confirmation window) and terminates the step's process group on expiry.
- `env` adds step-scoped static overrides; `passWorkloadEnv` defaults to `true` and can be set to `false` to isolate the step from injected workload secret environment variables.
- Any step failure fails closed, cleans up materialized startup files, and aborts container start. `preStart` never runs during `Live` file materialization, and changing `preStart` invalidates the launch contract so the container restarts cleanly.

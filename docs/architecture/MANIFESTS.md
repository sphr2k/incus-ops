# Native Manifest API v1alpha1

Status: Der lokale v1alpha1-Decoder validiert die Ressourcenbeispiele in Abschnitt 3–5. Der Vertrag umfasst auch nachgelagerte Funktionen, insbesondere die Auflösung effektiver Projekte, Server-Preflight und Laufzeit-Reconciliation.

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
- `deletionPolicy`: `Retain` (Standard), `Delete` nur opt-in plus globale Prune-Freigabe. Für VMs, StorageVolumes und andere persistente Ressourcen Retain im MVP fest; Rootdisk-Delete nur manuell. Kein Delete durch Auslassen einer Datei.
- `incus`: typisierter nativer payload, pro Kind erlaubte Felder. Bei Erweiterung neue Felder erst durch Schema-Review hinzufügen.
- `allowRestart` (nur Instance): explizite Erlaubnis für Cold-Updates; Default false für persistent, true für ausdrücklich disposable OCI. `RecreateRoot` erfordert Disposable und erlaubt den hierfür nötigen geplanten Stop/Start.

## 2. Ressourcen und native Typen

| Kind | Incus-API-Typen als Basis | MVP-Scope |
|---|---|---|
| Instance | `InstancesPost`, `InstancePut`, `InstanceStatePut` | P0 Create/Update/Power; OCI/System/VM, bestehende HAOS adoptieren |
| StorageVolume | `StorageVolumesPost`, `StorageVolumePut` | P0 custom filesystem (block später); Retain |
| SecretBinding | eigener Typ | P0, OCI env only |
| Profile | `ProfilesPost`, `ProfilePut` | P1; affects many instances, dependencies tracken |
| Network | `NetworksPost`, `NetworkPut` | P1 managed bridge, keine physische Host-Netzwerkänderung |
| NetworkACL | `NetworkACLsPost`, `NetworkACLPut` | P2 |
| Project | `ProjectsPost`, `ProjectPut` | Bootstrap/admin, nicht GitOps MVP |
| StoragePool | `StoragePoolsPost`, `StoragePoolPut` | Bootstrap/admin, nicht GitOps MVP |

Die Typnamen der Volume/Profile/Network-Kandidaten basieren auf dem bisherigen ADR und sind vor Code-Freeze gegen den ausgewählten Modulpfad zu prüfen. Native Instance-Typen sind im aktuellen main geprüft: Create enthält Name, Source, Type und Start zusätzlich zu Put; Put enthält auch Restore/DiskOnly. Daher Komposition/Wrapping statt ungefiltertem Embedding. Eigene generierte Allowlist oder explizit getypte Projektion, compile-time Mapping-Tests. Schema nicht automatisch bei Library-Update verbreitern. Ein fehlendes Feld ist nicht dasselbe wie `false` oder `[]`: Pointer/Presence-Mask oder AST-Presence-Tracking erforderlich. Beim Serialisieren nach API natives `ConfigMap` und `DevicesMap` beibehalten, bei YAML durchgehend Strings für Native-Map-Werte.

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
        boot.autostart: "true",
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

`powerState`: `Running`, `Stopped` oder `Unmanaged` (default Unmanaged, sofern nicht explizit gesetzt). `Running` ist gewünschter Incus-Status, nicht App-Gesundheit; darf bei Init-Fehler erst nach Backoff erneut versucht werden. Native Autostart-Optionen nicht gleichzeitig widersprüchlich zur Power Policy setzen; bei `Stopped` und explizitem `boot.autostart=true` Validierungsfehler. Kein automatischer Resume eines manuell gesetzten Frozen/Paused-Status ohne definierte Policy. Wartungsstop über Git oder Reconcile-Pause, nicht über manuelles Stoppen eines verwalteten Running-Objekts.

`rootLifecycle`: `Persistent` (default) oder `Disposable`; `updatePolicy`: `Manual` (default), `RecreateRoot` nur für ausdrücklich disposable OCI, nicht VM/Systemcontainer. Native `incus.source` ist Create-/Image-Intent, keine wiederholt auszuführende Aktion. Für Adoption existierender Instanzen darf source fehlen; keine Erstellung ohne Quelle bzw. explizite Empty-Policy. Zulässige Source-Varianten im MVP: image/local fingerprint und OCI registry; `migration`, `copy`, Snapshot-Restore/Backup-Import etc. nur außerhalb kontinuierlicher Reconciliation. VM-/Systemcontainer-OS-Updates innerhalb des Guests, Image-Manifest nicht als Update-Anweisung. Native `ephemeral: true`, `restore`, `disk_only`, `start` als User-Spec, `volatile.*`, `image.*` und `stateful`-Operationen ablehnen. `architecture`, `type`, Root-Pool/Source und nicht live-updatable Konfigurationsfelder getrennt klassifizieren; bei Unsicherheit blockieren statt neu erstellen. `incus.config`/`devices` standardmäßig explizite verwaltete Felder, nicht volle PUT-Replacement-Semantik; siehe Reconciliation.

### Neue VM aus einem Bootstrap-Image (Entwurf)

Das Beispiel zeigt das vorgesehene KYAML-Format für die Erstanlage einer VM aus einer XZ-komprimierten QCOW2. Die Unterstützung für `bootstrapImage` ist für eine separate Implementierung vorgesehen. Der Entwurf verlangt eine HTTPS-URL ohne Zugangsdaten aus einem freigegebenen Ursprung und den SHA-256 der komprimierten Datei in kleingeschriebener Hexschreibweise. Er ist auf `virtual-machine` mit expliziter Architektur und den Lifecycle-Werten `Persistent`, `Manual` und `Retain` beschränkt.

```kyaml
---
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
    bootstrapImage: {
      url: "https://images.example.org/vms/example-x86_64.qcow2.xz",
      sha256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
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

Der Entwurf sieht `bootstrapImage` als Alternative zu `incus.source` vor. Aus dem geprüften Download entsteht per Import ein nativer Incus-Fingerprint für die Erstanlage. Ein geänderter Download-Digest meldet `ImageUpdatePending` und erhält die Rootdisk. Fehlt eine zuvor verwaltete persistente VM, meldet der Reconciler `RecoveryRequired`.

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
        boot.autostart: "true",
        security.protection.delete: "true",
      },
    },
  },
}
```

Erfordert manuelles Erstellen/Import der HAOS-VM und explizite Adoption. `devices` bleiben unowned, solange nicht angegeben; USB und Bridge bewusst erst nach Funktionsprüfung deklarieren. HAOS Secure-Boot-Einstellung der Gast-VM nicht mit Secure Boot des IncusOS-Hosts verwechseln. VM nicht über init-Wrapper verwalten.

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

Native `type=custom` intern erzwingen; keine image-/instance-Volumes manipulieren. `content_type`, pool, project, name immutable. Resize nur wenn Capability/Storage-Treiber sicher unterstützt, kein Shrink im MVP. Keine automatische Löschung, kein implizites Copy/Import. Referenzen aus `devices` automatisch auf managed Volume im selben effektiven Projekt auflösen; externes existierendes Volume als Referenz zulässig und nicht adoptieren. Volume `used_by` vor jeder riskanten Operation prüfen. Keine automatische Initialkopie (`initial.copy`) für Secret-Socket- oder Wrapper-Volumes.

## 5. SecretBinding API

```yaml
---
{
  apiVersion: "incus-ops.io/v1alpha1",
  kind: "SecretBinding",
  metadata: {
    name: "demo-secrets",
    project: "home",
  },
  spec: {
    instanceRef: {
      kind: "Instance",
      name: "demo",
    },
    provider: "doppler",
    env: [{
      name: "API_KEY",
      key: "DEMO_API_KEY",
    }, {
      name: "DATABASE_URL",
      key: "DEMO_DATABASE_URL",
    }],
  },
}
```

Ein Binding pro OCI-Instanz im MVP, n:1-Merging später. `provider` ist Alias aus Bootstrap-Config; kein URL, Config-Scope, Token oder Dynamic-Lease vom Workload bestimmbar. `env` Namen eindeutig, POSIX-konventionell, keine NUL/`=`; Secret-Keys validieren, keine frei formulierten Templates, keine Werte. Kollision mit explizitem `environment.API_KEY` ablehnen; Image-Default darf bewusst überschrieben werden. Sensible Environment-Namen wie `LD_PRELOAD`, `LD_LIBRARY_PATH`, `PATH` für Injection standardmäßig sperren; Workload-Code bleibt vertrauenswürdig für eigene Secrets, aber Startup nicht durch zufällige Providerwerte verändern. Keine `optional`-Secrets im MVP; fehlend != leer, leerer Wert grundsätzlich erlaubt sofern Provider liefert. SecretBinding-Entfernung sperrt bisherigen Listener und verlangt geregelten Restart/Neuaufbau des Launch Contracts. Bereits gestartete Prozesse behalten ihre Werte bis zum Stop; Revocation kann sie nicht rückwirkend entfernen. Keine VM-/LXC-Injection im MVP.

## 6. Parsing, Normalisierung und Schema

Ressourcenmanifeste können eingerücktes YAML, [KYAML](https://kubernetes.io/docs/reference/encodings/kyaml/) oder kompatible JSON-Objekte verwenden. Mehrere Dokumente lassen sich mit `---` trennen. Lokale Validierung und Git-Snapshots lesen dieselbe Eingabe mit dem gemeinsamen Decoder. Dieser prüft doppelte und nichtstring Schlüssel sowie Merge-Keys, Anchors, Aliases und explizite Tags vor dem Rendern. Er rendert anschließend intern KYAML und validiert die gerenderte Fassung mit denselben strikten Feld- und Typprüfungen. Boolesche Werte werden als `true` oder `false` geschrieben. Native String-Maps erwarten weiterhin Strings. Daher beispielsweise `limits.cpu: "1"` und `boot.autostart: "false"` schreiben. Dokument-/Datei-/Repo-Größenlimits, Pfadvalidierung, keine Symlinks außerhalb des Arbeitsbaums, keine Submodules/Exec-/Kustomize-Plugins. `apiVersion` Dispatch explizit; unbekannte Version/Kind lässt die gesamte neue Revision nicht aktiv werden. Keine stillen Defaults, die Ressourcen verändern: Defaulting dokumentieren und deterministisch vor Hashing anwenden. Kanonischer Hash über validiertes normalisiertes JSON, sortierte Map-Keys, Listenreihenfolge erhalten wo semantisch (Profiles/argv). Git-SHA und specHash getrennt; Kommentare/Whitespace ändern nicht die Spec. Schema als versioniertes JSON Schema aus kontrollierten Typen plus manuelle Cross-Field-Regeln; Unit-/Golden-Tests pro Kind, negative Tests, Roundtrips. Keine Annahme dass Go Embedding bei yaml/json automatisch gleich serialisiert.

## 7. Export, Format und Tooling

```sh
incus-ops reconcile validate -project example manifest.yaml binding.json
```

Der Befehl prüft die angegebenen Dateien als gemeinsamen Satz ohne Serververbindung. `-project` liefert den Standard für ein fehlendes `metadata.project`. Er prüft deklarierte Identitäten, Referenzform und Zyklen im Satz. Effektive Projektzuordnung und Existenz externer Abhängigkeiten erfordern einen Server. Für ein Binding an eine bestehende Instanz ohne `source` muss der spätere Preflight den tatsächlichen OCI-Typ bestätigen.

Der erste Decoder akzeptiert Retain, Custom-Volumes vom Typ `filesystem` und Image-Quellen per lokalem Fingerprint oder HTTPS-OCI-Registry. Die statische Allowlist für native Config umfasst `limits.cpu`, `limits.memory`, `boot.autostart`, `security.protection.delete`, `oci.entrypoint` und `oci.cwd` bei Instanzen sowie `size` bei Volumes. Explizite Geräte sind auf Disks aus Storage-Pools begrenzt. Umgebungswerte in `incus.config` sind in diesem Stand nicht freigegeben. Für Secrets gibt es Referenzen über `SecretBinding`. Explizites `null` ablehnen, stattdessen Felder auslassen. Der lokale Befehl liest bis zu 128 Dateien mit zusammen höchstens 1 MiB und 1024 Dokumenten.

`incus-ops render` zeigt kanonische desired Manifeste; `plan` zeigt create/update/no-op/block/prune mit redacted Diff, niemals secret-bearing Felder oder komplette native GETs ausgeben. Später `import` native Instance/Volume in Manifest (nur lesend; Credentials/volatile/image/restore entfernen; explizite Adoption separat). Optionaler Compose-Importer als Übersetzer, keine Runtime-Abhängigkeit und kein eigener Stack-Kind im MVP. Verzeichnisse als Gruppierung, Source-Pfad explizit. Kustomize später nur ohne ausführbare Plugins.

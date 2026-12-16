# VictoriaMetrics mit File und Doppler-Secret

Dieses Beispiel zeigt die GitOps-Quelle für ein Incus-Projekt. Der veröffentlichte Betriebsweg für VictoriaMetrics und Grafana steht im [Monitoring-Beispiel](../README.md).

- Projekt `monitoring`, Bridge `monitoring-net` und Pool `metrics` legt OpenTofu im privaten Deployment an. Die Manifeste referenzieren sie nur über den Namen: beide Management-Rollen und VictoriaMetrics über `networkRef`, das Volume über `pool`. Incus vergibt die Adressen per DHCP.
- [storage.yaml](storage.yaml) deklariert das persistente Daten-Volume.
- [providers.yaml](providers.yaml) deklariert den Doppler-Provider. Sein Service Token liegt nicht im Manifest, sondern im Bootstrap-Volume `ops-credentials` unter `providers/doppler` (ADR-044). Management-Credentials sind ebenfalls Bootstrap-Eingabe und stehen in keinem Manifest.
- [management.yaml](management.yaml) enthält das gemeinsame `Image` und die zwei `Instance`-Manifeste für Reconciler und Broker. `IncusOps` ordnet ihnen die Rollen zu und referenziert die Broker-Provider. Der Digest im `Image` muss im privaten Deployment durch den verifizierten Release-Digest ersetzt werden.
- [victoriametrics.yaml](victoriametrics.yaml) enthält das gepinnte Image, die Scrape-Datei, das TLS-Secret sowie die Instanz und ihre Mounts.

```sh
incus-ops reconcile validate projects/incus-ops/examples/monitoring/gitops/*.yaml
```

Der Reconciler stellt die Scrape-Datei schreibgeschützt bereit. Init liefert die drei gewählten TLS-Ausgaben im privaten RAM-Dateisystem aus. Der Incus-Scrape braucht ein Zertifikat mit nativer Metrics-Rolle und einem auf dem Testsystem gültigen Servernamen. Die Beispiel-Hostnamen und das Profil werden im privaten Deployment an dessen Netz angepasst. [Issue #75](https://github.com/sphr2k/incus-ops/issues/75)

Die Manifestvalidierung umfasst die vollständige Quelle. `incus-ops bootstrap` prüft den verifizierten Snapshot und die erforderlichen Referenzen. Mit `-apply` und der bestätigten Revision prüft der lokale Bootstrap Projekt, Pools und Netze, bereitet die Credential-Volumes vor, startet beide Rollen und übergibt die Schreibfreigabe. Der private Wrapper liest die konfigurierten Doppler-Quellen und übergibt die Werte über geschützte Dateien. [Bootstrap-Vertrag](../../../../../docs/architecture/OPERATIONS.md#zielvertrag-für-lokalen-bootstrap-und-übergabe) · [Issue #77](https://github.com/sphr2k/incus-ops/issues/77)


### Scrape Incus through a Unix socket

For a collector on the same host, set `metricsConsumerRef: {name: victoriametrics}`
in `IncusOps.spec`. On a running deployment this is a management handoff of the
reconciler's role settings, without an image change: incus-ops creates the shifted
metrics volume for the consumer, and the reconciler gets the `-incus-metrics`
switch and its writable mount. Removing or changing the reference removes the
previous switch and mount, and keeps the previous volume. The release must support
the metrics socket handoff. Replace the Incus job in
the scrape file with the following job. The static target supplies the
`instance` label. The request travels over the socket.

```yaml
- job_name: incus
  metrics_path: /metrics
  scrape_interval: 60s
  static_configs:
    - targets: ["incus"]
      labels:
        __unix_socket__: /ops-incus-metrics/metrics.sock
```

VictoriaMetrics Single-Node supports this scrape from v1.148.0. Remove the TLS
secret and its three file mounts if the workload uses only the socket job.

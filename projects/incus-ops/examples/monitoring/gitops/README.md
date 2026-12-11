# VictoriaMetrics mit File und Doppler-Secret

Dieses Beispiel zeigt die GitOps-Quelle für ein Incus-Projekt. Der veröffentlichte Betriebsweg für VictoriaMetrics und Grafana steht im [Monitoring-Beispiel](../README.md).

- [project.yaml](project.yaml) deklariert das verwaltete Projekt und seine Incus-Features.
- [network.yaml](network.yaml) deklariert die gemeinsame, von Incus verwaltete Bridge. Beide Management-Rollen und VictoriaMetrics referenzieren das Objekt über `networkRef`. Incus vergibt die Adressen per DHCP.
- [storage.yaml](storage.yaml) deklariert den Pool und das persistente Daten-Volume.
- [providers.yaml](providers.yaml) deklariert mit `ManagementConfiguration` die Management- und Provider-Credentials auf getrennten geschützten Volumes; beide gehören dem Reconciler, der Broker erhält keines. Der Slot `providers.doppler.token` wählt den Service Token des Doppler-Providers.
- [management.yaml](management.yaml) enthält das gemeinsame `Image` und die zwei `Instance`-Manifeste für Reconciler und Broker. `IncusOps` ordnet ihnen die Rollen zu und referenziert Broker-Provider und Credentials. Der Digest im `Image` muss im privaten Deployment durch den verifizierten Release-Digest ersetzt werden.
- [victoriametrics.yaml](victoriametrics.yaml) enthält das gepinnte Image, die Scrape-Datei, das TLS-Secret sowie die Instanz und ihre Mounts.

```sh
incus-ops reconcile validate projects/incus-ops/examples/monitoring/gitops/*.yaml
```

Der Reconciler stellt die Scrape-Datei schreibgeschützt bereit. Init liefert die drei gewählten TLS-Ausgaben im privaten RAM-Dateisystem aus. Der Incus-Scrape braucht ein Zertifikat mit nativer Metrics-Rolle und einem auf dem Testsystem gültigen Servernamen. Die Beispiel-Hostnamen und das Profil werden im privaten Deployment an dessen Netz angepasst. [Issue #75](https://github.com/sphr2k/incus-ops/issues/75)

Die Manifestvalidierung umfasst die vollständige Quelle. `incus-ops bootstrap` prüft den verifizierten Snapshot und die erforderlichen Referenzen. Mit `-apply` und der bestätigten Revision bereitet der lokale Bootstrap Projekt, Pools und Credential-Volumes vor, startet beide Rollen und übergibt die Schreibfreigabe. Der private Wrapper liest die konfigurierten Doppler-Quellen und übergibt die Werte über geschützte Dateien. [Bootstrap-Vertrag](../../../../../docs/architecture/OPERATIONS.md#zielvertrag-für-lokalen-bootstrap-und-übergabe) · [Issue #77](https://github.com/sphr2k/incus-ops/issues/77)


### Scrape Incus through a Unix socket

For a collector on the same host, set `metricsConsumerRef: {name: victoriametrics}`
in `IncusOps.spec`. Use a release that supports the metrics socket to provision
the management role and the read-only consumer mount. Replace the Incus job in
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

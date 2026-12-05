# VictoriaMetrics mit File und Doppler-Secret

Dieses Beispiel beschreibt den Workload im Zielvertrag aus #75. Der veröffentlichte Betriebsweg steht im [Monitoring-Beispiel](../README.md).

Die GitOps-Quelle enthält zusätzlich genau ein `Project`, das Management-Deployment und zwei `SecretProvider`-Ressourcen. Der Provider `doppler` verweist auf einen dafür freigegebenen Secret-Output aus `localFile`. Der lokale Bootstrap hinterlegt den Service Token dort. Die Deklarationen legen weder den Token noch die später von VictoriaMetrics abgerufenen TLS-Werte in Git ab. [Bootstrap](../../../docs/architecture/OPERATIONS.md#zielvertrag-für-lokalen-bootstrap-und-übergabe) · [Provider-Vertrag](../../../docs/architecture/SECRETS.md#secretprovider-im-zielvertrag)

## storage.yaml

```yaml
apiVersion: incus-ops.io/v1alpha1
kind: StoragePool
metadata:
  name: metrics
spec:
  deletionPolicy: Retain
  incus:
    driver: dir
---
apiVersion: incus-ops.io/v1alpha1
kind: StorageVolume
metadata:
  name: victoriametrics-data
spec:
  pool: metrics
  deletionPolicy: Retain
  incus:
    content_type: filesystem
```

## victoriametrics.yaml

```yaml
apiVersion: incus-ops.io/v1alpha1
kind: File
metadata:
  name: victoriametrics-scrape
spec:
  content: |
    global:
      scrape_interval: 60s

    scrape_configs:
      - job_name: incus
        scheme: https
        metrics_path: /1.0/metrics
        static_configs:
          - targets: ["incus-api.monitoring.test:8444"]
        tls_config:
          ca_file: /run/incus-ops/secrets/incus-ca.crt
          cert_file: /run/incus-ops/secrets/metrics.crt
          key_file: /run/incus-ops/secrets/metrics.key
      - job_name: incus-ops-reconcile
        static_configs:
          - targets: ["incus-ops-reconcile.monitoring.test:9090"]
      - job_name: incus-ops-broker
        static_configs:
          - targets: ["incus-ops-broker.monitoring.test:9090"]
---
apiVersion: incus-ops.io/v1alpha1
kind: Secret
metadata:
  name: victoriametrics-tls
spec:
  provider: doppler
  keys:
    incus-ca.crt: INCUS_METRICS_CA
    metrics.crt: INCUS_METRICS_CLIENT_CERT
    metrics.key: INCUS_METRICS_CLIENT_KEY
---
apiVersion: incus-ops.io/v1alpha1
kind: Instance
metadata:
  name: victoriametrics
spec:
  powerState: Running
  rootLifecycle: Disposable
  updatePolicy: Manual
  deletionPolicy: Retain
  storagePool: metrics
  mounts:
    data:
      volume: victoriametrics-data
      path: /vm-data
  files:
    /vm-config/scrape.yaml:
      fileRef: victoriametrics-scrape
    /run/incus-ops/secrets/incus-ca.crt:
      secretRef:
        name: victoriametrics-tls
        key: incus-ca.crt
    /run/incus-ops/secrets/metrics.crt:
      secretRef:
        name: victoriametrics-tls
        key: metrics.crt
    /run/incus-ops/secrets/metrics.key:
      secretRef:
        name: victoriametrics-tls
        key: metrics.key
  incus:
    type: container
    profiles:
      - monitoring-private
    config:
      boot.autostart: 'false'
      oci.entrypoint: /victoria-metrics-prod -promscrape.config=/vm-config/scrape.yaml -storageDataPath=/vm-data -retentionPeriod=90d
    source:
      type: image
      protocol: oci
      server: https://registry-1.docker.io
      alias: victoriametrics/victoria-metrics@sha256:322a7a92fdcc269280e9c38af94c83bc76827a31b792acbc60e44394e7f29c20
```

Der Pool `metrics` gilt für Rootdisk und Daten-Mount. Die Messdaten liegen im Retain-Volume `victoriametrics-data`. Der Reconciler mountet die Scrape-Datei schreibgeschützt. Init liefert die drei gewählten TLS-Ausgaben im privaten RAM-Dateisystem aus. Der Incus-Scrape braucht ein Zertifikat mit nativer Metrics-Rolle und einem auf dem Testsystem gültigen Servernamen. Die Beispiel-Hostnamen und das Profil werden im privaten Deployment an dessen Netz angepasst. [Issue #75](https://github.com/sphr2k/incus-ops/issues/75)

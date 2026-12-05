# VictoriaMetrics mit File und Doppler-Secret

Dieses Beispiel zeigt die GitOps-Quelle für ein Incus-Projekt. Der veröffentlichte Betriebsweg für VictoriaMetrics und Grafana steht im [Monitoring-Beispiel](../README.md).

- [project.yaml](project.yaml) deklariert das verwaltete Projekt und seine Incus-Features.
- [network.yaml](network.yaml) deklariert die gemeinsame, von Incus verwaltete Bridge. Beide Management-Rollen und VictoriaMetrics referenzieren das Objekt über `networkRef`. Incus vergibt die Adressen per DHCP.
- [storage.yaml](storage.yaml) deklariert den Pool und das persistente Daten-Volume.
- [providers.yaml](providers.yaml) trennt die Credentials für Reconciler und Broker. Der Doppler-Provider referenziert den für ihn freigegebenen Service Token aus dem geschützten localFile-Volume.
- [management.yaml](management.yaml) enthält das gemeinsame `Image` und die zwei `Instance`-Manifeste für Reconciler und Broker. `IncusOps` ordnet ihnen die Rollen zu und referenziert Broker-Provider und Credentials. Der Digest im `Image` muss im privaten Deployment durch den verifizierten Release-Digest ersetzt werden.
- [victoriametrics.yaml](victoriametrics.yaml) enthält das gepinnte Image, die Scrape-Datei, das TLS-Secret sowie die Instanz und ihre Mounts.

```sh
incus-ops reconcile validate examples/monitoring/gitops/*.yaml
```

Der Reconciler stellt die Scrape-Datei schreibgeschützt bereit. Init liefert die drei gewählten TLS-Ausgaben im privaten RAM-Dateisystem aus. Der Incus-Scrape braucht ein Zertifikat mit nativer Metrics-Rolle und einem auf dem Testsystem gültigen Servernamen. Die Beispiel-Hostnamen und das Profil werden im privaten Deployment an dessen Netz angepasst. [Issue #75](https://github.com/sphr2k/incus-ops/issues/75)

Die Manifestvalidierung umfasst die vollständige Quelle. `incus-ops bootstrap` prüft den verifizierten Snapshot und die erforderlichen Referenzen. Mit `-apply` und der bestätigten Revision bereitet der lokale Bootstrap Projekt, Pools und Credential-Volumes vor, startet beide Rollen und übergibt die Schreibfreigabe. Der private Wrapper liest die konfigurierten Doppler-Quellen und übergibt die Werte über geschützte Dateien. [Bootstrap-Vertrag](../../../docs/architecture/OPERATIONS.md#zielvertrag-für-lokalen-bootstrap-und-übergabe) · [Issue #77](https://github.com/sphr2k/incus-ops/issues/77)

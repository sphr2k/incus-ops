# ADR-017 — VictoriaMetrics and Grafana for local observability

Date: 2026-12-04 | Status: accepted (stack selection); implementation details proposed.
Applies to design-v0.2 and complements OPERATIONS.md and ARCHITECTURE.md. Takes precedence over any conflicting monitoring assumptions. ADR-014 through ADR-016 remain unchanged.

## Context and decision

The owner has selected VictoriaMetrics (VM) and Grafana for basic remote monitoring of the single-host IncusOS environment. Run both as separate native OCI instances on the reference host, declaratively managed by incus-ops once available. Monitoring is a homelab workload, not a dependency or additional role of the incus-ops binary. Publish generic examples only; keep deployment-specific endpoints and credentials private.

Use VictoriaMetrics Single-Node for direct Prometheus-compatible scraping, time-series storage and query API. Grafana uses its Prometheus-compatible data source for visualization. Do not deploy Prometheus, vmagent, an additional metrics exporter for Incus, or distributed VictoriaMetrics components without a demonstrated need. Monitoring must not block workload startup or reconciliation.

## Data flow

```text
IncusOS /1.0/metrics --HTTPS/mTLS--> VictoriaMetrics
incus-ops reconcile /metrics ------> VictoriaMetrics
incus-ops broker /metrics ---------> VictoriaMetrics
Grafana ---------------------------> VictoriaMetrics query API
Operator --private management access--> Grafana
```

The incus-ops metrics endpoints are proposed application interfaces, not existing implementations. Keep them on the private monitoring network. Expose bounded, low-cardinality counters, gauges and histograms for reconcile success/errors/duration, source freshness, observer connection and resync, pending operations, broker request latency/failures and offline cache use (if implemented). No secret values, secret names, tokens, arbitrary Git URLs, or raw error text as metric labels. Broker instrumentation must not expose policy or credential contents.

## Deployment defaults (proposed)

- Incus: dedicated `core.metrics_address` on a private interface, port 8444; `core.metrics_authentication=true`. A dedicated Incus certificate of type `metrics` grants scraper access, never administrative API privileges. Validate server certificate and SAN; no insecure TLS bypass. Provision and rotate credentials out of band or via a verified secret/file provisioning path. Do not depend on unimplemented file injection.
- VictoriaMetrics: `-promscrape.config=/etc/vm/scrape.yaml`, `-storageDataPath=/data`, `-retentionPeriod=90d`. Start with 60-second Incus scraping, adjust using measured collection cost. Initial disk budget and resource limits to be tuned empirically, not fixed in the spec. Separate persistent custom volume, Retain policy; disposable OCI root filesystem.
- Grafana: provision data source and version-controlled dashboards as files, using the VictoriaMetrics internal HTTP endpoint. Match data-source scrape interval to actual collection interval. Use Incus upstream dashboard 19727 as a starting point; strip Loki panels and dependency if logs are not collected. Grafana state in a separate retained volume, or fully provisioned where possible. Authentication required; do not expose anonymous access publicly.
- Use version/digest-pinned OCI images in private Git manifests. Keep metrics-only certificate private key outside Git and Incus configuration. Explicitly protect any credential volume and exclude it from unencrypted backups.

Illustrative scrape configuration (placeholders, not validated against the installed host):

```yaml
scrape_configs:
  - job_name: incus
    scrape_interval: 60s
    scheme: https
    metrics_path: /1.0/metrics
    static_configs:
      - targets: ["incus.home:8444"]
    tls_config:
      ca_file: /tls/server.crt
      cert_file: /tls/metrics.crt
      key_file: /tls/metrics.key
      # Set server_name only if needed to match the trusted certificate SAN.
```

## Coverage and limitations

Incus supplies CPU, memory, process, network and disk metrics for running instances and selected internal metrics. Grafana should show host/instance availability, resource utilization, storage consumption where exposed, and incus-ops health. Verify native IncusOS coverage of physical host temperature, SMART/NVMe health, battery, filesystem/pool health and host pressure. Do not assume a node-exporter OCI instance can observe the immutable host without extra permissions; evaluate supported APIs before adding any host-level collector.

No local system can detect its own complete power or network outage reliably from outside. External availability checks are optional separate infrastructure. Loki, vmalert, Alertmanager, remote-write, and a VictoriaMetrics MCP integration remain optional extensions, not MVP requirements. Existing Incus UI and a potential MCP remain independent administrative interfaces.

## Acceptance criteria

1. Both OCI instances can be deployed/recreated through native manifests without losing retained data or dashboards.
2. VictoriaMetrics successfully scrapes Incus using TLS and a metrics-only certificate; administrative API access using that certificate fails.
3. Grafana visualizes actual Incus instance metrics and historical values after restart; dashboards are reproducibly provisioned from Git.
4. Metrics retention and resource consumption are measured on the reference host; adjust interval/retention if needed.
5. Reconciler and broker expose no secret contents via metrics; outage of monitoring has no effect on their essential behavior.
6. Monitoring endpoints are not exposed publicly; verify access controls and demonstrate backup/restore of necessary configuration.

## Consequences

Two additional small persistent OCI workloads, no additional orchestration system. Historical metrics survive restart, while complete host failure also takes local monitoring offline. The selected stack is accepted; exact retention, resource limits, access method and additional host metrics remain provisional. No deployment, hardware changes or runtime verification have occurred.

## References

- https://linuxcontainers.org/incus/docs/main/metrics/
- https://linuxcontainers.org/incus/docs/main/server_config/
- https://docs.victoriametrics.com/victoriametrics/single-server-victoriametrics/
- https://grafana.com/grafana/dashboards/19727-incus/

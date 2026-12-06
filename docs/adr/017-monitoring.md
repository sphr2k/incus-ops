# ADR-017 — VictoriaMetrics and Grafana for local observability

Date: 2026-12-04 | Status: accepted (stack selection); implementation details proposed.
Applies to design-v0.2 and complements OPERATIONS.md and ARCHITECTURE.md. Takes precedence over any conflicting monitoring assumptions. ADR-014 through ADR-016 remain unchanged.

## Context and decision

VictoriaMetrics and Grafana provide remote monitoring of the single-host deployment in [ADR-001](001-incusos.md). Run both as separate native OCI instances, managed by incus-ops as ordinary workloads. Publish generic examples and keep deployment-specific endpoints and credentials in private configuration.

Use VictoriaMetrics Single-Node for direct Prometheus-compatible scraping, time-series storage and query API. Grafana uses its Prometheus-compatible data source for visualization. Do not deploy Prometheus, vmagent, an additional metrics exporter for Incus, or distributed VictoriaMetrics components without a demonstrated need. Monitoring must not block workload startup or reconciliation.

## Data flow

```text
Incus /1.0/metrics ----HTTPS/mTLS---> VictoriaMetrics
incus-ops reconcile /metrics ------> VictoriaMetrics
incus-ops broker /metrics ---------> VictoriaMetrics
Grafana ---------------------------> VictoriaMetrics query API
Operator --private management access--> Grafana
```

The reconciler and broker expose optional Prometheus-compatible `/metrics` endpoints on the private monitoring network. The [endpoint contract](../architecture/OPERATIONS.md#incus-ops-metrics) defines the exported samples. Incus-ops uses role-specific registries and bounds outcome labels. Broker instrumentation exposes neither policy contents nor credential contents.

For a co-located scrape, `IncusOps.spec.metricsConsumerRef` can select one
container in the managed project. The reconciler reuses its pinned Incus API
connection to collect that project's metrics. The dedicated Unix socket serves
`GET /metrics` for project samples and `GET /readyz` for the reconciler's bounded
source readiness signal. The selected workload gets a read-only
mount of its own volume. A different consumer uses a different volume. The
broker remains independent of Incus credentials. Server-wide metric samples
are excluded from the socket. The direct mTLS scrape below also works for
remote collectors.

## Portable scrape discovery (proposed extension)

Declare project-scoped `ScrapeTarget` resources in the same verified Git source as application workloads. They describe a Prometheus-compatible pull endpoint (managed instance/network reference or external HTTP(S) URL), not a particular scraper. The management roles are ordinary targets; no special discovery API or extra runtime role is required.

Reuse the native observer and COSI state from [ADR-004](004-cosi-gitops.md) for running instance addresses and coverage. A logical discovery controller derives deterministic Prometheus file-SD target groups and publishes them atomically to a dedicated controller-owned volume, exposed read-only only to declared scraper consumers. No scraper receives management credentials. Keep target identity stable across IP changes; omit unresolved or unsafe dynamic targets rather than guessing addresses. Monitoring failure does not block the workload lifecycle or core reconciliation.

The scraper owns scrape jobs, authentication/TLS, metric relabeling, storage and alerts. VictoriaMetrics remains the reference deployment, not an API dependency. Prometheus and VictoriaMetrics must consume the same discovery output; verify the portable subset (including interval and timeout overrides) against pinned versions. Existing Incus socket and mTLS collection remain independent. No automatic network exposure, general management API, full scrape-configuration generator or additional operator.

Alternatives: static scrape YAML remains supported but requires manual address maintenance; a scraper-specific operator would introduce unnecessary coupling; HTTP discovery would add a listener and its trust boundary without a demonstrated need for this co-located deployment. File discovery avoids those costs but requires explicit volume ownership, consumer binding and handling of stale publication on failure.

Implementation and acceptance are tracked in [#153](https://github.com/sphr2k/incus-ops/issues/153); operational instrumentation remains under [#17](https://github.com/sphr2k/incus-ops/issues/17). This section is a proposed design extension, not a claim of implemented behavior.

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

Incus supplies CPU, memory, process, network and disk metrics for running instances and selected internal metrics. Grafana covers instance availability, resource utilization and incus-ops health. The project-scoped Incus 7.7 scrape on Debian/Kairos covered instance metrics. Physical temperature, SMART/NVMe health, battery state and host pressure were outside the observed scope. [Reference measurements](https://github.com/sphr2k/incus-ops/issues/18)

No local system can detect its own complete power or network outage reliably from outside. External availability checks are optional separate infrastructure. Loki, vmalert, Alertmanager, remote-write, and a VictoriaMetrics MCP integration remain optional extensions, not MVP requirements. Existing Incus UI and a potential MCP remain independent administrative interfaces.

## Acceptance criteria

1. Both OCI instances can be deployed/recreated through native manifests without losing retained data or dashboards.
2. VictoriaMetrics successfully scrapes Incus using TLS and a metrics-only certificate; administrative API access using that certificate fails.
3. Grafana visualizes actual Incus instance metrics and historical values after restart; dashboards are reproducibly provisioned from Git.
4. Metrics retention and resource consumption are measured on the reference host; adjust interval/retention if needed.
5. Reconciler and broker expose no secret contents via metrics; outage of monitoring has no effect on their essential behavior.
6. Monitoring endpoints are not exposed publicly; verify access controls and demonstrate backup/restore of necessary configuration.

## Consequences

VictoriaMetrics and Grafana run as separate OCI workloads with retained volumes. The reference test verified historical queries after restart. A complete host failure also takes local monitoring offline. [Reference measurements](https://github.com/sphr2k/incus-ops/issues/18)

## References

- https://linuxcontainers.org/incus/docs/main/metrics/
- https://linuxcontainers.org/incus/docs/main/server_config/
- https://docs.victoriametrics.com/victoriametrics/single-server-victoriametrics/
- https://grafana.com/grafana/dashboards/19727-incus/

## Portable application discovery

A logical controller in the reconciler combines verified `ScrapeTarget`
declarations with the Incus observer's runtime network projection. It publishes
standard file-SD JSON. Scrapers supply their own configuration and transport
credentials. The existing Incus metrics socket and direct mTLS pull continue
independently.

The publisher owns one project-local discovery volume per explicitly authorized
scraper. Each consumer receives a read-only mount of its volume. The publisher
uses the native custom-volume SFTP endpoint and requires atomic POSIX rename.
Broker state, policy, control sockets and credentials are outside this volume.
Removed consumers receive an empty discovery file even if their instance is
retained.

Publication retries independently of workload reconciliation. A failed
replacement leaves the previous complete file visible and marks the discovery
output stale. A disconnected observer removes dynamic targets as soon as the
publisher can replace that file. If publication itself is unavailable, the
scraper can keep using old addresses and could reach a reassigned IP. The
scraper's access and TLS policy must account for that possibility. The
controller reinitializes owned discovery volumes to empty on startup.

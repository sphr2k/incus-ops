# VictoriaMetrics and Grafana on Incus

The [native resources](resources/observability.yaml) run VictoriaMetrics Single-Node v1.157.0 and Grafana 13.3.2 from pinned OCI image digests. Both use a separate retained filesystem volume. Grafana provisions its Prometheus data source and the *Incus and incus-ops* dashboard from files.

Validate the resource set before using it as a Git source.

```sh
incus-ops reconcile validate --project monitoring resources/observability.yaml
```

Set the reconciler's Git path to `examples/monitoring/resources` when using this layout. Keep the site-specific copies of `files`, certificates, passwords and endpoint configuration in private deployment storage. Only the files in `resources` use the incus-ops manifest format.

## Prepare the monitoring project

1. Use a project with an isolated storage-volume namespace and the local pool. Create a `monitoring-private` profile with the project's private network attachment. Allow VictoriaMetrics to reach the Incus metrics and both incus-ops metrics listeners. Limit access to VictoriaMetrics and Grafana to the private network or an authenticated management ingress.
2. Scrape `/1.0/metrics` on an existing private `core.https_address` listener or on a dedicated private `core.metrics_address`, with `core.metrics_authentication=true` in either case. Register a certificate of native type `metrics` and keep its private key separate from administrative credentials. Configure both incus-ops run roles with private `--metrics-listen` addresses. Copy the [scrape template](files/victoriametrics/scrape.yaml) into the private configuration and substitute its reserved hostnames and ports. The Incus scrape hostname must match the server certificate DNS SAN, or set `server_name` in the scrape TLS configuration to the verified SAN.
3. Before allowing the workloads to start, provision the following custom filesystem volumes in the same project and pool. Use the supported Incus volume file API to create the directories and upload the files. Set volume namespace ownership and permissions so only the intended instance can read private files.

| Volume | Content | Access |
| --- | --- | --- |
| `victoriametrics-config` | `/scrape.yaml` from the private configuration | Mounted read-only in VictoriaMetrics |
| `victoriametrics-tls` | `/server.crt`, `/metrics.crt`, `/metrics.key` | Mounted read-only in VictoriaMetrics. Restrict the key to its process identity |
| `grafana-config` | The [Grafana config and provisioning tree](files/grafana), including the datasource with its private VictoriaMetrics URL | Mounted read-only in Grafana |
| `grafana-auth` | `/admin_password` containing the initial administrator password | Mounted read-only in Grafana. Restrict access to Grafana UID 472 |
| `grafana-data` | A writable `/store` directory | Managed retained volume. Create `/store` with ownership writable by Grafana UID 472 before the first start |

The reconciler creates `grafana-data` and `victoriametrics-data` from the resource manifests. Apply the volumes first, initialize the Grafana directory, and allow power changes only when the file prerequisites are in place. Start from copies of the templates so the Grafana provider directory and dashboard path match the configured mount. The Grafana entrypoint clears the image-provided path overrides so its data and provisioning paths come from the mounted INI file. Grafana reads `admin_password` when initializing an empty database. Subsequent password changes use Grafana's own account management.

## Verify persistence

For a disposable project test, restrict the metrics certificate to the test project and give the Incus job a one-element `params.project` list with that project name. When retaining only project instance metrics, use a `metric_relabel_configs` keep rule on that project's `project` label. The request's project parameter selects instance metrics, and the keep rule also drops unlabelled server-wide samples from the stored data.

Check `/api/v1/targets` and query `up` through the private VictoriaMetrics endpoint. The Incus and both incus-ops scrape jobs should have samples. Using the metrics certificate, confirm Incus metrics are accessible and the administrative Incus API is denied. Sign in to Grafana and check the provisioned dashboard against the same recorded series.

Capture sample timestamps, then restart the workloads and query the same interval. Keep the two data volumes attached through updates and restores. Keep a separate backup for any private file-provisioning inputs and protect it with the same access controls as the source files.

## Measure scrape and storage costs

Record `scrape_duration_seconds`, `scrape_samples_scraped` and `scrape_samples_post_metric_relabeling` for the Incus job over several scrape intervals. Record container CPU time and memory use alongside the retained-volume size before and after the same window. If the storage driver reports zero usage for a populated volume, use the logical file size and label it as such. Include the initial database and provisioning overhead when evaluating the storage budget.

In a disposable project, test the configured retention window by importing synthetic timestamped samples on both sides of the cutoff. Check the raw export and the change in `vm_rows_ignored_total{reason="small_timestamp"}`. Repeat the export of the in-window sample after a normal restart. Physical cleanup depends on the VictoriaMetrics partition and merge schedule. [VictoriaMetrics retention](https://docs.victoriametrics.com/victoriametrics/single-server-victoriametrics/#retention)

- [Incus metrics and certificates](https://linuxcontainers.org/incus/docs/main/metrics/)
- [VictoriaMetrics Single-Node](https://docs.victoriametrics.com/victoriametrics/single-server-victoriametrics/)
- [Grafana file provisioning](https://grafana.com/docs/grafana/latest/administration/provisioning/)

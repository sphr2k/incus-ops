# VictoriaMetrics and Grafana on Incus

The [VictoriaMetrics GitOps design example](gitops/README.md) shows the proposed File and Secret references from #75.

The [native resources](resources/observability.yaml) run VictoriaMetrics Single-Node and Grafana from pinned OCI image digests. Both use a separate retained filesystem volume. Grafana provisions its Prometheus data source and the *Incus and incus-ops* dashboard from files.

Validate the resource set before using it as a Git source.

```sh
incus-ops reconcile validate --project monitoring resources/observability.yaml
```

Set the reconciler's Git path to `projects/incus-ops/examples/monitoring/resources` when using this layout. Keep the site-specific copies of `files`, certificates, passwords and endpoint configuration in private deployment storage. Only the files in `resources` use the incus-ops manifest format.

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

Capture sample timestamps, then restart the workloads and query the same interval. Keep the two data volumes attached through updates and restores. The example uses a 60-second scrape interval and 90-day retention. Measure Incus scrape duration, VictoriaMetrics resource use and storage growth before tuning the reference deployment. Keep a separate backup for any private file-provisioning inputs and protect it with the same access controls as the source files.

- [Incus metrics and certificates](https://linuxcontainers.org/incus/docs/main/metrics/)
- [VictoriaMetrics Single-Node](https://docs.victoriametrics.com/victoriametrics/single-server-victoriametrics/)
- [Grafana file provisioning](https://grafana.com/docs/grafana/latest/administration/provisioning/)


### Broker control RPC

For a fresh deployment using a compatible release, add
`-broker-control-rpc` to the bootstrap apply command to select the
dedicated Unix socket. No workload manifest changes are required.
Existing deployments require a separately approved migration; see
[operations and migration](../../docs/architecture/OPERATIONS.md#broker-control-rpc-migration).

## Application scrape discovery

The [ScrapeTarget examples](scrape-discovery/) assume an ordinary running
`example-app` instance with one usable address on its named `private`
network and a scraper declared as a container in the same project. Add each
authorized scraper to `IncusOps.spec.scrapeDiscoveryConsumerRefs` using an
entry such as `{name: victoriametrics}`. Include the target manifests in the
verified Git resource root. Point the scraper at the mounted file with the
[sample scrape configuration](scrape-discovery/scraper.yaml). Put scraper
configuration in its own file and keep its TLS and authentication policy there.

The discovery file has its own read-only volume for each authorized scraper.
Keep the existing project Incus metrics socket or mTLS scrape configured
separately. A target declaration makes no changes to routes, listeners,
firewalls or target instances.
